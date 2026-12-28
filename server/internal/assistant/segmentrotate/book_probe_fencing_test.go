package segmentrotate

import (
	"context"
	"sync"
	"testing"
	"time"

	"pgregory.net/rapid"
)

type gatedProbeHost struct {
	fakeHost
	mu       sync.Mutex
	onProbe  func(ctx context.Context, seg ActiveSegment) (int, int, bool)
	callHist []ActiveSegment
}

func (h *gatedProbeHost) ProbeMetrics(ctx context.Context, seg ActiveSegment, p Policy) (int, int, bool) {
	h.mu.Lock()
	h.callHist = append(h.callHist, seg)
	fn := h.onProbe
	h.mu.Unlock()
	if fn != nil {
		return fn(ctx, seg)
	}
	return h.fakeHost.ProbeMetrics(ctx, seg, p)
}

func TestBookMetricsFencesStaleProbeCancelAndEpoch(t *testing.T) {
	now := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	ref := NewRef("server", "main")
	pol := NewPolicy(true, 30, 3, 1000, 60, 30, true, true)

	t.Run("stale ProbeMetrics completing after NoteSuccess does not repopulate old cache", func(t *testing.T) {
		var book Book
		segOld := NewActiveSegment(ref, 10, now.Add(-40*time.Minute)).WithEpoch(1)

		host := &gatedProbeHost{
			fakeHost: fakeHost{
				ready:    true,
				policy:   pol,
				targets:  []Ref{ref},
				eligible: map[Ref]ActiveSegment{ref: segOld},
			},
			onProbe: func(_ context.Context, _ ActiveSegment) (int, int, bool) {
				// Simulate a rotation completing concurrently while ProbeMetrics is in flight.
				book.NoteSuccess(ref, now, 10*time.Minute)
				return 1, 50, true
			},
		}

		// Sweep runs ProbeMetrics (which sees NoteSuccess mid-flight) and must not cache segOld.
		book.Sweep(context.Background(), host, now)

		book.mu.Lock()
		e := book.entries[ref]
		probed := e != nil && e.probed
		retryAt := time.Time{}
		if e != nil {
			retryAt = e.retryProbeAt
		}
		book.mu.Unlock()
		if probed || !retryAt.IsZero() {
			t.Fatalf("stale ProbeMetrics after NoteSuccess polluted cache: probed=%v retryProbeAt=%v", probed, retryAt)
		}
	})

	t.Run("canceled sweep context does not arm ProbeRetryDelay backoff", func(t *testing.T) {
		var book Book
		seg := NewActiveSegment(ref, 10, now.Add(-40*time.Minute)).WithEpoch(1)
		canceledCtx, cancel := context.WithCancel(context.Background())

		calls := 0
		host := &gatedProbeHost{
			fakeHost: fakeHost{
				ready:    true,
				policy:   pol,
				targets:  []Ref{ref},
				eligible: map[Ref]ActiveSegment{ref: seg},
			},
			onProbe: func(ctx context.Context, _ ActiveSegment) (int, int, bool) {
				calls++
				if calls == 1 {
					cancel()
					return 0, 0, false
				}
				return 3, 100, true
			},
		}

		if started := book.Sweep(canceledCtx, host, now); started != 0 {
			t.Fatalf("canceled sweep started %d rotations, want 0", started)
		}
		// Immediately retrying 1 second later (< ProbeRetryDelay=5m) with a live context must probe and rotate.
		if started := book.Sweep(context.Background(), host, now.Add(time.Second)); started != 1 || calls != 2 {
			t.Fatalf("post-cancel sweep got started=%d calls=%d, want 1 and 2 (retryProbeAt wrongly armed)", started, calls)
		}
	})

	t.Run("logical epoch change invalidates cached probe for same physical segment", func(t *testing.T) {
		var book Book
		segE1 := NewActiveSegment(ref, 10, now.Add(-40*time.Minute)).WithEpoch(1)
		segE2 := NewActiveSegment(ref, 10, now.Add(-40*time.Minute)).WithEpoch(2)

		calls := 0
		host := &gatedProbeHost{
			fakeHost: fakeHost{
				ready:    true,
				policy:   pol,
				targets:  []Ref{ref},
				eligible: map[Ref]ActiveSegment{ref: segE1},
			},
			onProbe: func(_ context.Context, seg ActiveSegment) (int, int, bool) {
				calls++
				if seg.epoch == 1 {
					return 0, 50, true
				}
				return 3, 200, true
			},
		}

		if started := book.Sweep(context.Background(), host, now); started != 0 || calls != 1 {
			t.Fatalf("epoch 1 sweep: started=%d calls=%d", started, calls)
		}
		host.eligible[ref] = segE2
		if started := book.Sweep(context.Background(), host, now.Add(time.Minute)); started != 1 || calls != 2 {
			t.Fatalf("epoch 2 sweep reused stale epoch 1 cache: started=%d calls=%d, want 1 and 2", started, calls)
		}
	})
}

func TestBookMetricsProbeFencingProperty(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		var book Book
		ref := NewRef("server", "main")
		pol := NewPolicy(true, 30, 3, 1000, 60, 30, true, true)
		base := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

		steps := rapid.IntRange(3, 16).Draw(rt, "steps")
		curTime := base
		for step := range steps {
			curTime = curTime.Add(5 * time.Second)
			epoch := int64(rapid.IntRange(1, 3).Draw(rt, "epoch"))
			rev := int64(rapid.IntRange(1, 3).Draw(rt, "rev"))
			seg := NewActiveSegment(ref, rev, base.Add(-time.Hour)).WithEpoch(epoch)
			mode := rapid.IntRange(0, 3).Draw(rt, "mode") // 0: ok, 1: fail(live), 2: fail(canceled), 3: concurrent NoteSuccess

			switch mode {
			case 0:
				probedCalled := false
				host := &gatedProbeHost{
					fakeHost: fakeHost{ready: true, policy: pol, targets: []Ref{ref}, eligible: map[Ref]ActiveSegment{ref: seg}},
					onProbe: func(context.Context, ActiveSegment) (int, int, bool) {
						probedCalled = true
						return 1, 10, true
					},
				}
				_, _, ok := book.metrics(context.Background(), host, ref, seg, curTime, pol)
				if probedCalled && !ok {
					rt.Fatalf("step %d: live ok probe returned false", step)
				}
			case 1:
				host := &gatedProbeHost{
					fakeHost: fakeHost{ready: true, policy: pol, targets: []Ref{ref}, eligible: map[Ref]ActiveSegment{ref: seg}},
					onProbe:  func(context.Context, ActiveSegment) (int, int, bool) { return 0, 0, false },
				}
				book.metrics(context.Background(), host, ref, seg, curTime, pol)
			case 2:
				cctx, cancel := context.WithCancel(context.Background())
				host := &gatedProbeHost{
					fakeHost: fakeHost{ready: true, policy: pol, targets: []Ref{ref}, eligible: map[Ref]ActiveSegment{ref: seg}},
					onProbe: func(context.Context, ActiveSegment) (int, int, bool) {
						cancel()
						return 0, 0, false
					},
				}
				book.mu.Lock()
				beforeRetry := time.Time{}
				if e := book.entries[ref]; e != nil {
					beforeRetry = e.retryProbeAt
				}
				book.mu.Unlock()
				book.metrics(cctx, host, ref, seg, curTime, pol)
				book.mu.Lock()
				afterRetry := time.Time{}
				if e := book.entries[ref]; e != nil {
					afterRetry = e.retryProbeAt
				}
				book.mu.Unlock()
				if afterRetry.After(beforeRetry) {
					rt.Fatalf("step %d: canceled probe armed retryProbeAt=%v (was %v)", step, afterRetry, beforeRetry)
				}
			case 3:
				host := &gatedProbeHost{
					fakeHost: fakeHost{ready: true, policy: pol, targets: []Ref{ref}, eligible: map[Ref]ActiveSegment{ref: seg}},
					onProbe: func(context.Context, ActiveSegment) (int, int, bool) {
						book.NoteSuccess(ref, curTime, time.Minute)
						return 2, 20, true
					},
				}
				// Force an uncached probe by using a fresh epoch after NoteSuccess.
				book.NoteSuccess(ref, curTime, time.Minute)
				book.metrics(context.Background(), host, ref, seg, curTime, pol)
				book.mu.Lock()
				e := book.entries[ref]
				polluted := e != nil && (e.probed || !e.retryProbeAt.IsZero())
				book.mu.Unlock()
				if polluted {
					rt.Fatalf("step %d: stale probe after concurrent NoteSuccess polluted cache", step)
				}
			}
		}
	})
}
