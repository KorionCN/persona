package orchestrator_test

import (
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/node/agentexec/usagequota/orchestrator"
	"pgregory.net/rapid"
)

func TestIdentityCacheStaleLoadDoesNotOverwriteAfterInvalidate(t *testing.T) {
	cache := orchestrator.NewIdentityCache()
	t0 := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)

	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan struct{})

	go func() {
		defer close(done)
		cache.Get(t0, 5*time.Minute, func() (orchestrator.Identity, bool) {
			close(started)
			<-release
			return orchestrator.NewIdentity("old@example.com", "Pro", "old-key"), true
		})
	}()

	<-started
	cache.Invalidate()
	close(release)
	<-done

	var freshCalls atomic.Int32
	got, ok := cache.Get(t0.Add(time.Second), 5*time.Minute, func() (orchestrator.Identity, bool) {
		freshCalls.Add(1)
		return orchestrator.NewIdentity("new@example.com", "Ultra", "new-key"), true
	})
	if freshCalls.Load() != 1 || !ok || got.Name() != "new@example.com" || got.AccountKey() != "new-key" {
		t.Fatalf("stale load poisoned cache across Invalidate: freshCalls=%d ok=%v got=%+v", freshCalls.Load(), ok, got)
	}
}

func TestIdentityCacheConcurrentOlderLoadDoesNotOverwriteNewerCommit(t *testing.T) {
	cache := orchestrator.NewIdentityCache()
	t0 := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)

	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan struct{})

	go func() {
		defer close(done)
		cache.Get(t0, 5*time.Minute, func() (orchestrator.Identity, bool) {
			close(started)
			<-release
			return orchestrator.NewIdentity("stale@example.com", "Free", "stale-key"), true
		})
	}()

	<-started
	// A second caller completes with newer identity while the first is still blocked.
	got2, ok2 := cache.Get(t0.Add(10*time.Second), 5*time.Minute, func() (orchestrator.Identity, bool) {
		return orchestrator.NewIdentity("fresh@example.com", "Pro", "fresh-key"), true
	})
	if !ok2 || got2.AccountKey() != "fresh-key" {
		t.Fatalf("second load failed: ok=%v got=%+v", ok2, got2)
	}

	close(release)
	<-done

	var probeCalls atomic.Int32
	cached, ok := cache.Get(t0.Add(20*time.Second), 5*time.Minute, func() (orchestrator.Identity, bool) {
		probeCalls.Add(1)
		return orchestrator.NewIdentity("unexpected@example.com", "Pro", "unexpected"), true
	})
	if probeCalls.Load() != 0 || !ok || cached.AccountKey() != "fresh-key" {
		t.Fatalf("older concurrent load overwrote newer cached entry: probeCalls=%d ok=%v cached=%+v", probeCalls.Load(), ok, cached)
	}
}

func TestRapidIdentityCacheInvalidationGenerationFence(t *testing.T) {
	t.Setenv("RAPID_CHECKS", "60")
	base := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)

	rapid.Check(t, func(rt *rapid.T) {
		cache := orchestrator.NewIdentityCache()
		ttl := time.Duration(rapid.Int64Range(1, 10).Draw(rt, "ttl_min")) * time.Minute
		staleOK := rapid.Bool().Draw(rt, "stale_ok")
		midOp := rapid.SampledFrom([]string{"invalidate", "invalidate_and_refresh", "concurrent_refresh"}).Draw(rt, "mid_op")

		started := make(chan struct{})
		release := make(chan struct{})
		done := make(chan struct{})

		go func() {
			defer close(done)
			cache.Get(base, ttl, func() (orchestrator.Identity, bool) {
				close(started)
				<-release
				if !staleOK {
					return orchestrator.Identity{}, false
				}
				return orchestrator.NewIdentity("stale@example.com", "Pro", "stale-key"), true
			})
		}()

		<-started
		step := 1
		var expectedKey string
		var expectCacheHit bool
		switch midOp {
		case "invalidate":
			cache.Invalidate()
			expectCacheHit = false
		case "invalidate_and_refresh":
			cache.Invalidate()
			expectedKey = fmt.Sprintf("fresh-%d", step)
			cache.Get(base.Add(time.Second), ttl, func() (orchestrator.Identity, bool) {
				return orchestrator.NewIdentity(expectedKey+"@example.com", "Pro", expectedKey), true
			})
			expectCacheHit = true
		case "concurrent_refresh":
			expectedKey = fmt.Sprintf("concurrent-%d", step)
			cache.Get(base.Add(time.Second), ttl, func() (orchestrator.Identity, bool) {
				return orchestrator.NewIdentity(expectedKey+"@example.com", "Pro", expectedKey), true
			})
			expectCacheHit = true
		}

		close(release)
		<-done

		var postCalls atomic.Int32
		got, ok := cache.Get(base.Add(2*time.Second), ttl, func() (orchestrator.Identity, bool) {
			postCalls.Add(1)
			return orchestrator.NewIdentity("after@example.com", "Pro", "after-key"), true
		})
		if expectCacheHit {
			if postCalls.Load() != 0 || !ok || got.AccountKey() != expectedKey {
				rt.Fatalf("midOp=%s staleOK=%v: expected cached %q with 0 calls, got calls=%d ok=%v key=%q",
					midOp, staleOK, expectedKey, postCalls.Load(), ok, got.AccountKey())
			}
		} else {
			if postCalls.Load() != 1 || !ok || got.AccountKey() != "after-key" {
				rt.Fatalf("midOp=%s staleOK=%v: expected re-probe after invalidate, got calls=%d ok=%v key=%q",
					midOp, staleOK, postCalls.Load(), ok, got.AccountKey())
			}
		}
	})
}
