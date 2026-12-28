package wecom

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/nwverse/persona/sdk/go/ext"
	"github.com/nwverse/persona/sdk/go/exttest"
	"github.com/nwverse/persona/sdk/go/wire"
	"pgregory.net/rapid"
)

func newTestExtHub(t testing.TB) *ext.Hub {
	t.Helper()
	hubCh := make(chan *ext.Hub, 1)
	minManifest := []byte(`{"id":"wecom","version":"0.0.0-test","contributes":{"connectors":[{"id":"wecom","name":"WeCom","capabilities":["status","login"]}]}}`)
	_ = exttest.Start(t, minManifest, exttest.Serve(t, ext.Program{
		ID:      ID,
		Version: "0.0.0-test",
		Init: func(_ context.Context, _ *ext.Init, hub *ext.Hub) (map[string]any, error) {
			hubCh <- hub
			return map[string]any{"connectors": []wire.ConnectorItem{Item()}}, nil
		},
	}))
	return <-hubCh
}

func wecomInit(locale string) *ext.Init {
	return &ext.Init{InitializeParams: wire.InitializeParams{
		Extension: &wire.ExtensionInfo{ID: ID},
		Hub:       wire.HubInfo{Locale: locale},
	}}
}

func waitBotRunCtx(t testing.TB, b *Bot) context.Context {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		b.mu.Lock()
		rctx := b.runCtx
		b.mu.Unlock()
		if rctx != nil {
			return rctx
		}
		runtimeGosched()
	}
	t.Fatal("timed out waiting for Bot.Run to start")
	return nil
}

func runtimeGosched() {
	// Yield without a fixed sleep.
	ch := make(chan struct{})
	go func() { close(ch) }()
	<-ch
}

func TestProgramReinitReplacesBotCancelsPriorRunAndResetsSentRefs(t *testing.T) {
	hub1 := newTestExtHub(t)
	hub2 := newTestExtHub(t)
	p := &program{}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	if _, err := p.init(ctx, wecomInit("en"), hub1); err != nil {
		t.Fatalf("first init: %v", err)
	}
	bot1, err := p.theBot()
	if err != nil {
		t.Fatal(err)
	}
	if bot1.lang() != "en" {
		t.Fatalf("first bot lang = %q, want en", bot1.lang())
	}
	runCtx1 := waitBotRunCtx(t, bot1)

	// Record a completed ref in p.sent under generation 0.
	_, err = p.sent.do(ctx, "ref-shared", "0", func() (wire.ChannelSendResult, error) {
		return wire.ChannelSendResult{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// Re-initialize with hub2 and Japanese locale.
	if _, err := p.init(ctx, wecomInit("ja"), hub2); err != nil {
		t.Fatalf("second init: %v", err)
	}
	bot2, err := p.theBot()
	if err != nil {
		t.Fatal(err)
	}
	if bot2 == bot1 {
		t.Fatal("re-init kept the previous Bot instance instead of installing the new hub/locale")
	}
	if bot2.lang() != "ja" {
		t.Fatalf("second bot lang = %q, want ja", bot2.lang())
	}
	select {
	case <-runCtx1.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("re-init did not cancel previous Bot.Run context")
	}

	// Reusing ref-shared on the new bot must NOT replay bot1's cached result.
	called := false
	_, err = p.sent.do(ctx, "ref-shared", "0", func() (wire.ChannelSendResult, error) {
		called = true
		return wire.ChannelSendResult{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !called {
		t.Fatal("re-init retained stale sentRefs entry instead of executing for new bot")
	}
}

func TestProgramFailedReinitFailsClosedAndCancelsPriorBot(t *testing.T) {
	hub1 := newTestExtHub(t)
	p := &program{}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	if _, err := p.init(ctx, wecomInit("en"), hub1); err != nil {
		t.Fatalf("first init: %v", err)
	}
	bot1, err := p.theBot()
	if err != nil {
		t.Fatal(err)
	}
	runCtx1 := waitBotRunCtx(t, bot1)

	if _, err := p.init(ctx, nil, nil); err == nil {
		t.Fatal("expected error for nil init params")
	}

	if _, err := p.connector(ctx, "status", nil); err == nil {
		t.Fatal("failed re-init left previous Bot serving connector.status")
	} else {
		var extErr *ext.Error
		if !errors.As(err, &extErr) || extErr.Code != wire.ErrorCodeNotInitialized {
			t.Fatalf("status error after failed re-init = %v, want not_initialized", err)
		}
	}
	select {
	case <-runCtx1.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("failed re-init did not cancel previous Bot.Run context")
	}
}

func TestProgramInitLifecycleRapid(t *testing.T) {
	hub := newTestExtHub(t)
	rapid.Check(t, func(rt *rapid.T) {
		p := &program{}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var curBot *Bot
		var curRunCtx context.Context
		wantLang := ""

		steps := rapid.IntRange(1, 15).Draw(rt, "steps")
		for i := range steps {
			op := rapid.IntRange(0, 2).Draw(rt, "op")
			switch op {
			case 0: // valid init with randomized locale
				loc := rapid.SampledFrom([]string{"en", "ja", "zh-Hans"}).Draw(rt, "loc")
				prevRun := curRunCtx
				if _, err := p.init(ctx, wecomInit(loc), hub); err != nil {
					rt.Fatalf("step %d: valid init failed: %v", i, err)
				}
				if prevRun != nil {
					select {
					case <-prevRun.Done():
					case <-time.After(2 * time.Second):
						rt.Fatalf("step %d: displaced Bot.Run was not canceled", i)
					}
				}
				b, err := p.theBot()
				if err != nil || b == curBot || b.lang() != loc {
					rt.Fatalf("step %d: bot after init: b=%v prev=%v lang=%q want=%q err=%v", i, b, curBot, b.lang(), loc, err)
				}
				curBot = b
				curRunCtx = waitBotRunCtx(t, b)
				wantLang = loc

				// Every fresh init must not replay refs from earlier inits.
				called := false
				if _, err := p.sent.do(ctx, "ref-x", "0", func() (wire.ChannelSendResult, error) {
					called = true
					return wire.ChannelSendResult{}, nil
				}); err != nil || !called {
					rt.Fatalf("step %d: stale sentRef replayed after re-init: called=%v err=%v", i, called, err)
				}

			case 1: // failed init (nil params or nil hub)
				prevRun := curRunCtx
				if rapid.Bool().Draw(rt, "nilAll") {
					_, err := p.init(ctx, nil, nil)
					if err == nil {
						rt.Fatalf("step %d: nil init succeeded", i)
					}
				} else {
					_, err := p.init(ctx, wecomInit("en"), nil)
					if err == nil {
						rt.Fatalf("step %d: nil hub init succeeded", i)
					}
				}
				if prevRun != nil {
					select {
					case <-prevRun.Done():
					case <-time.After(2 * time.Second):
						rt.Fatalf("step %d: failed init did not cancel displaced Bot.Run", i)
					}
				}
				curBot = nil
				curRunCtx = nil
				wantLang = ""

			case 2: // check status RPC behavior
				_, err := p.connector(ctx, "status", nil)
				if curBot == nil {
					if err == nil {
						rt.Fatalf("step %d: status succeeded while uninitialized", i)
					}
				} else {
					if err != nil {
						rt.Fatalf("step %d: status failed while initialized: %v", i, err)
					}
					if curBot.lang() != wantLang {
						rt.Fatalf("step %d: lang=%q, want %q", i, curBot.lang(), wantLang)
					}
				}
			}
		}
	})
}
