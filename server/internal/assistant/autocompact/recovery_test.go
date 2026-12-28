package autocompact

import (
	"context"
	"fmt"
	"runtime"
	"sync"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/nwverse/persona/server/internal/prompts"
)

func waitCond(t testing.TB, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		runtime.Gosched()
	}
}

func TestRecoveryCacheNewerEpochPreemptsStalePrewarmAndFencesCompletion(t *testing.T) {
	var c Cache
	key := [2]string{"mac", "conv-1"}

	started1 := make(chan struct{})
	release1 := make(chan struct{})
	done1 := make(chan struct{})

	c.Prepare(t.Context(), key, 1, func(context.Context) prompts.CompactRecovery {
		close(started1)
		<-release1
		defer close(done1)
		return prompts.CompactRecovery{
			Legacy: []prompts.RecoveryEntry{{Source: "epoch-1", Text: "stale"}},
		}
	})
	<-started1

	// Epoch 2 starts while epoch 1 is still in flight; it must not be dropped by busy[key].
	done2 := make(chan struct{})
	c.Prepare(t.Context(), key, 2, func(context.Context) prompts.CompactRecovery {
		defer close(done2)
		return prompts.CompactRecovery{
			Legacy: []prompts.RecoveryEntry{{Source: "epoch-2", Text: "fresh"}},
		}
	})

	select {
	case <-done2:
	case <-time.After(time.Second):
		close(release1)
		t.Fatal("newer epoch 2 Prepare was dropped while older epoch 1 prewarm was in flight")
	}

	waitCond(t, "epoch 2 cached", func() bool {
		got, ok := c.Load(key, 2)
		return ok && len(got.Legacy) == 1 && got.Legacy[0].Source == "epoch-2"
	})

	// Now let stale epoch 1 finish: it must NOT overwrite epoch 2's cached entry.
	close(release1)
	<-done1
	waitCond(t, "cache idle", func() bool { return !c.Preparing(key) })

	got, ok := c.Load(key, 2)
	if !ok || len(got.Legacy) != 1 || got.Legacy[0].Source != "epoch-2" {
		t.Fatalf("Load(key, 2) after stale epoch 1 completion = (%+v, %v), want epoch-2 preserved", got, ok)
	}
}

func TestRecoveryCacheStaleEpochNeverOverwritesNewerCachedEntry(t *testing.T) {
	var c Cache
	key := [2]string{"mac", "conv-2"}

	// First populate epoch 5 cleanly.
	c.Prepare(t.Context(), key, 5, func(context.Context) prompts.CompactRecovery {
		return prompts.CompactRecovery{
			Legacy: []prompts.RecoveryEntry{{Source: "epoch-5", Text: "current"}},
		}
	})
	waitCond(t, "epoch 5 cached", func() bool {
		got, ok := c.Load(key, 5)
		return ok && len(got.Legacy) == 1 && got.Legacy[0].Source == "epoch-5"
	})
	waitCond(t, "epoch 5 idle", func() bool { return !c.Preparing(key) })

	// A stale epoch 3 prewarm arriving after epoch 5 is cached must not clobber epoch 5.
	ran := make(chan struct{})
	c.Prepare(t.Context(), key, 3, func(context.Context) prompts.CompactRecovery {
		close(ran)
		return prompts.CompactRecovery{
			Legacy: []prompts.RecoveryEntry{{Source: "epoch-3", Text: "stale"}},
		}
	})
	select {
	case <-ran:
		waitCond(t, "epoch 3 idle", func() bool { return !c.Preparing(key) })
	case <-time.After(50 * time.Millisecond):
		// Skipping stale Prepare outright is also valid.
	}

	got, ok := c.Load(key, 5)
	if !ok || len(got.Legacy) != 1 || got.Legacy[0].Source != "epoch-5" {
		t.Fatalf("Load(key, 5) = (%+v, %v), want epoch-5 preserved", got, ok)
	}
}

func TestRecoveryCacheEpochMonotonicityProperty(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		var c Cache
		key := [2]string{"mac", "conv-prop"}
		n := rapid.IntRange(2, 6).Draw(rt, "n")

		// Draw random epochs and random release order to exercise out-of-order completions.
		epochs := make([]int64, n)
		timedOut := make([]bool, n)
		for i := range n {
			epochs[i] = int64(rapid.IntRange(1, 5).Draw(rt, fmt.Sprintf("epoch_%d", i)))
			timedOut[i] = rapid.Bool().Draw(rt, fmt.Sprintf("timeout_%d", i))
		}

		// Launch epochs sequentially (overlapping only when strictly newer) and release in reverse order.
		releases := make([]chan struct{}, n)
		var wg sync.WaitGroup
		var maxStarted int64
		var launchedIdx []int
		for i := range n {
			ep := epochs[i]
			to := timedOut[i]
			rel := make(chan struct{})
			releases[i] = rel
			started := make(chan struct{})
			wasLaunched := false
			c.Prepare(context.Background(), key, ep, func(context.Context) prompts.CompactRecovery {
				wg.Add(1)
				defer wg.Done()
				close(started)
				<-rel
				if to {
					return prompts.CompactRecovery{TimedOut: true}
				}
				return prompts.CompactRecovery{
					Legacy: []prompts.RecoveryEntry{{Source: fmt.Sprintf("ep-%d", ep)}},
				}
			})
			// Only strictly higher epochs (or when nothing is busy) are guaranteed to run.
			if ep > maxStarted {
				select {
				case <-started:
					wasLaunched = true
					maxStarted = ep
				case <-time.After(time.Second):
					for j := range i {
						select {
						case <-releases[j]:
						default:
							close(releases[j])
						}
					}
					rt.Fatalf("strictly newer epoch %d (prev max %d) did not launch", ep, maxStarted)
				}
			} else {
				// Same/older epoch while a >= epoch is already in flight must be ignored; wait briefly only if nothing was started.
				select {
				case <-started:
					wasLaunched = true
				default:
				}
			}
			if wasLaunched {
				launchedIdx = append(launchedIdx, i)
			} else {
				close(rel)
			}
		}

		// Release launched prewarms in reverse order so older epochs finish last.
		for k := len(launchedIdx) - 1; k >= 0; k-- {
			idx := launchedIdx[k]
			close(releases[idx])
			runtime.Gosched()
		}
		wg.Wait()
		waitCond(t, "all prewarms idle", func() bool { return !c.Preparing(key) })

		// The newest launched epoch determines whether Load(key, maxStarted) hits or was timed out.
		if maxStarted > 0 {
			lastIdx := launchedIdx[len(launchedIdx)-1]
			got, ok := c.Load(key, maxStarted)
			if timedOut[lastIdx] {
				if ok {
					rt.Fatalf("expected miss for timed-out newest epoch %d, got %+v", maxStarted, got)
				}
			} else if !ok || len(got.Legacy) != 1 || got.Legacy[0].Source != fmt.Sprintf("ep-%d", maxStarted) {
				rt.Fatalf("Load(key, %d) = (%+v, %v), want ep-%d", maxStarted, got, ok, maxStarted)
			}
		}
	})
}
