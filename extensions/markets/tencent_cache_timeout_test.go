package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"pgregory.net/rapid"
)

type blockingBodyReader struct {
	started chan struct{}
	ctx     context.Context
}

func (b *blockingBodyReader) Read([]byte) (int, error) {
	select {
	case b.started <- struct{}{}:
	default:
	}
	<-b.ctx.Done()
	return 0, b.ctx.Err()
}

func (b *blockingBodyReader) Close() error { return nil }

type stubRoundTripper func(*http.Request) (*http.Response, error)

func (fn stubRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

func TestTencentBodyReadDeadlineDoesNotPoisonConnectorStatus(t *testing.T) {
	started := make(chan struct{}, 1)
	tc := newTencent(tencentHosts{
		quote:  "https://qt.example.test",
		search: "https://smartbox.example.test",
		kline:  "https://kline.example.test",
		mkline: "https://mkline.example.test",
	})
	tc.http = &http.Client{Transport: stubRoundTripper(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       &blockingBodyReader{started: started, ctx: r.Context()},
		}, nil
	})}

	src := &txMarket{t: tc, m: mCN}
	p := &plugin{logf: t.Logf, srcs: sources{src}, readErrors: map[string]error{}}

	dlCtx, dlCancel := context.WithTimeout(t.Context(), 15*time.Millisecond)
	defer dlCancel()

	_, err := p.quote(dlCtx, Ref{"cn", "600519.SH"})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("quote err = %v, want context.DeadlineExceeded", err)
	}
	if err != context.DeadlineExceeded {
		t.Fatalf("tencent body-read deadline returned wrapped error %v instead of context.DeadlineExceeded", err)
	}
	stAny, _ := p.cStatus(t.Context(), nil, nil)
	st := stAny.(connectorStatus)
	if st.State != "ok" {
		t.Fatalf("caller body-read deadline poisoned connector status: %+v", st)
	}
}

func TestTencentCacheRefreshDoesNotEvictOtherEntries(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok-"+r.URL.RawQuery)
	}))
	defer srv.Close()

	tc := newTencent(tencentHosts{quote: srv.URL})
	tc.http = srv.Client()

	baseTime := time.Now().Add(-time.Hour)
	for i := 0; i < cacheKeep; i++ {
		u := fmt.Sprintf("%s/?k=%d", srv.URL, i)
		tc.cache[u] = cached{body: []byte("old"), at: baseTime.Add(time.Duration(i) * time.Second)}
	}
	// Refresh an existing key at full capacity: must update in place without evicting k=0.
	existing := fmt.Sprintf("%s/?k=%d", srv.URL, cacheKeep-1)
	if _, err := tc.get(t.Context(), existing, 0); err != nil {
		t.Fatalf("refresh existing key: %v", err)
	}
	oldest := fmt.Sprintf("%s/?k=0", srv.URL)
	if _, ok := tc.cache[oldest]; !ok {
		t.Fatalf("refreshing existing key evicted unrelated oldest entry %q (len=%d)", oldest, len(tc.cache))
	}
	if len(tc.cache) != cacheKeep {
		t.Fatalf("cache len = %d, want %d", len(tc.cache), cacheKeep)
	}
}

func TestTencentUSCodeRefreshDoesNotClearFullMap(t *testing.T) {
	tc := newTencent(tencentBase)
	src := &txMarket{t: tc, m: mUS}
	for i := 0; i < usCodeKeep; i++ {
		tc.usCode[fmt.Sprintf("SYM%d", i)] = fmt.Sprintf("SYM%d.OQ", i)
	}
	fields := make([]string, 60)
	fields[1] = "Sym0"
	fields[2] = "SYM0.OQ"
	fields[3] = "123.45"
	fields[4] = "120.00"
	fields[30] = "2026-12-28 15:00:00"
	if _, ok := src.parseQuote("SYM0", fields); !ok {
		t.Fatal("parseQuote failed")
	}
	if len(tc.usCode) != usCodeKeep {
		t.Fatalf("refreshing existing US symbol wiped usCode cache: len=%d, want %d", len(tc.usCode), usCodeKeep)
	}
}

func TestTencentCandlesNegativeLimitAndMinutesBounds(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "minute/query") {
			_, _ = io.WriteString(w, `{"code":0,"data":{"sh600519":{"data":{"date":"20261228","data":["0930 1500.00 100","-100 1400.00 150","2599 1600.00 200","1030 1510.00 250"]}}}}`)
			return
		}
		_, _ = io.WriteString(w, `{"code":0,"data":{"sh600519":{"qfqday":[["2026-12-28","1500","1510","1520","1490","100"]]}}}`)
	}))
	defer srv.Close()

	tc := newTencent(tencentHosts{quote: srv.URL, search: srv.URL, kline: srv.URL, mkline: srv.URL})
	tc.http = srv.Client()
	src := &txMarket{t: tc, m: mCN}

	// Negative n must not panic on slice bounds.
	cs, err := src.Candles(t.Context(), "600519.SH", "1D", -1, 0)
	if err != nil || len(cs) != 0 {
		t.Fatalf("Candles(n=-1) = (%v, %v), want empty nil error", cs, err)
	}

	// Minutes parser must reject out-of-range HHMM values (-100, 2599).
	mins, err := src.minutes(t.Context(), "sh600519", 0)
	if err != nil {
		t.Fatalf("minutes: %v", err)
	}
	if len(mins) != 2 {
		t.Fatalf("minutes accepted invalid HHMM entries: got %d candles (%+v), want 2", len(mins), mins)
	}
}

func TestTencentCacheBoundsProperty(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "body-"+r.URL.RawQuery)
	}))
	defer srv.Close()

	rapid.Check(t, func(rt *rapid.T) {
		tc := newTencent(tencentHosts{quote: srv.URL})
		tc.http = srv.Client()
		const smallPool = cacheKeep + 10
		ops := rapid.IntRange(1, 35).Draw(rt, "ops")
		// Pre-fill near capacity so every run exercises full-cache updates and evictions.
		base := time.Now().Add(-time.Hour)
		for i := 0; i < cacheKeep-2; i++ {
			tc.cache[fmt.Sprintf("%s/?k=%d", srv.URL, i)] = cached{body: []byte("init"), at: base.Add(time.Duration(i) * time.Millisecond)}
		}
		for step := 0; step < ops; step++ {
			k := rapid.IntRange(0, smallPool-1).Draw(rt, fmt.Sprintf("k_%d", step))
			u := fmt.Sprintf("%s/?k=%d", srv.URL, k)
			tc.mu.Lock()
			_, existed := tc.cache[u]
			beforeLen := len(tc.cache)
			tc.mu.Unlock()
			if _, err := tc.get(t.Context(), u, 0); err != nil {
				rt.Fatalf("get(%s): %v", u, err)
			}
			tc.mu.Lock()
			afterLen := len(tc.cache)
			_, present := tc.cache[u]
			tc.mu.Unlock()
			if !present {
				rt.Fatalf("key %s absent after get", u)
			}
			if afterLen > cacheKeep {
				rt.Fatalf("cache exceeded cap: %d > %d", afterLen, cacheKeep)
			}
			if existed && afterLen != beforeLen {
				rt.Fatalf("refreshing existing key changed cache size from %d to %d", beforeLen, afterLen)
			}
		}
	})
}
