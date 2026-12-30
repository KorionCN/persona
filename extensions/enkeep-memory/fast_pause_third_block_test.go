package main

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/curate"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/store"
)

func TestFastRunsWhileBackgroundPausedOnlyWhenItsOwnSwitchIsOn(t *testing.T) {
	for _, tc := range []struct {
		name        string
		fastMinutes int
		wantCalls   int32
	}{
		{name: "fast on", fastMinutes: 10, wantCalls: 1},
		{name: "fast off", fastMinutes: 0, wantCalls: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, err := store.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			now := time.Date(2026, 12, 20, 4, 0, 0, 0, time.UTC)
			cfg := curate.Defaults()
			cfg.PauseBackground = true
			cfg.FastMinutes = tc.fastMinutes
			cfg.BackfillDays = 0
			a := newApp()
			a.c = &curate.Curator{St: st, Cfg: cfg, Loc: time.UTC, Now: func() time.Time { return now }, Live: &curate.Live{}}
			a.fastStartupDelay = 0
			a.fastRunTimeout = 5 * time.Second
			var calls atomic.Int32
			a.fastRun = func(context.Context) error {
				calls.Add(1)
				return nil
			}
			t.Cleanup(a.Close)

			a.tick(context.Background())
			waitFastWG(t, a)
			if got := calls.Load(); got != tc.wantCalls {
				t.Fatalf("fast calls = %d, want %d", got, tc.wantCalls)
			}
		})
	}
}
