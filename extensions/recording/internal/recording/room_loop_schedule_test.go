package recordingext

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nwverse/persona-extensions/extensions/recording/internal/recording/docwriter"
	"github.com/nwverse/persona-extensions/extensions/recording/internal/recording/sessionport"
	"pgregory.net/rapid"
)

type hookedRoomDocs struct {
	*docwriter.Service
	onReadState func(ctx context.Context, id string)
}

func (h *hookedRoomDocs) ReadRecordingState(ctx context.Context, id string) (*docwriter.RecordingState, error) {
	if h.onReadState != nil {
		h.onReadState(ctx, id)
	}
	return h.Service.ReadRecordingState(ctx, id)
}

func waitMaintenanceIdle(l *maintenanceLoop) {
	l.mu.Lock()
	idle := l.idle
	l.mu.Unlock()
	if idle != nil {
		<-idle
	}
}

// A kickRoom arriving while a look is in flight (or a startRoom returning now) must immediately
// re-kick maintenance once the look finishes, without waiting for the next periodic tick.
func TestRoomLookReKicksMaintenanceWhenKickedInFlight(t *testing.T) {
	x := newRoomTest(t, "listener")
	x.ready()
	x.say(1)

	var (
		enteredFirst = make(chan struct{})
		releaseFirst = make(chan struct{})
		secondDone   = make(chan struct{})
		rounds       = make(chan struct{}, 8)
		calls        atomic.Int32
	)
	x.app.policySnapshot = func(context.Context, string) (sessionport.PolicySnapshot, error) {
		select {
		case rounds <- struct{}{}:
		default:
		}
		return sessionport.PolicySnapshot{}, nil
	}
	baseDocs := x.app.docs.(*docwriter.Service)
	x.app.docs = &hookedRoomDocs{
		Service: baseDocs,
		onReadState: func(_ context.Context, id string) {
			if id != botMeeting {
				return
			}
			switch calls.Add(1) {
			case 1:
				close(enteredFirst)
				<-releaseFirst
			case 2:
				close(secondDone)
			}
		},
	}

	// Drive maintenance strictly via kicks (ticks never fire) so a lost re-kick stalls permanently.
	neverTick := make(chan time.Time)
	loop := newMaintenanceLoop(x.app, neverTick)
	x.app.maintenance = loop
	x.app.looks.mu.Lock()
	x.app.looks.scanned = true
	clear(x.app.looks.due)
	x.app.looks.mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go loop.loop(ctx)

	// Start look #1 via kickRoom and wait until look #1 is in flight and round #1 is idle.
	x.app.kickRoom(botMeeting)
	select {
	case <-rounds:
	case <-time.After(3 * time.Second):
		t.Fatal("maintenance round #1 did not run")
	}
	select {
	case <-enteredFirst:
	case <-time.After(3 * time.Second):
		t.Fatal("look #1 did not start")
	}
	waitMaintenanceIdle(loop)

	// While look #1 is in flight, kickRoom again and wait for round #2 to run and skip it.
	x.app.kickRoom(botMeeting)
	select {
	case <-rounds:
	case <-time.After(3 * time.Second):
		t.Fatal("maintenance round #2 did not run")
	}
	waitMaintenanceIdle(loop)

	// Release look #1. Maintenance must be re-kicked immediately for the due look #2.
	close(releaseFirst)
	select {
	case <-secondDone:
	case <-time.After(500 * time.Millisecond):
		t.Fatalf("look #2 was never re-kicked after look #1 finished (calls=%d)", calls.Load())
	}

	cancel()
	_ = x.app.gate.drain(context.Background())
}

// Concurrent runRoomLooks calls must never launch overlapping lookAtRoom goroutines for the same recording.
func TestRunRoomLooksNeverOverlapsSameRecording(t *testing.T) {
	x := newRoomTest(t, "listener")
	x.ready()

	var (
		inFlight    atomic.Int32
		maxInFlight atomic.Int32
		gateOpen    = make(chan struct{})
	)
	baseDocs := x.app.docs.(*docwriter.Service)
	x.app.docs = &hookedRoomDocs{
		Service: baseDocs,
		onReadState: func(_ context.Context, id string) {
			if id != botMeeting {
				return
			}
			cur := inFlight.Add(1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			<-gateOpen
			inFlight.Add(-1)
		},
	}

	x.app.looks.mu.Lock()
	x.app.looks.scanned = true
	x.app.looks.mu.Unlock()

	for round := range 25 {
		gateOpen = make(chan struct{})
		x.app.lookAtRoomBy(botMeeting, x.now())

		const workers = 16
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(workers)
		for range workers {
			go func() {
				defer wg.Done()
				<-start
				x.app.runRoomLooks(context.Background())
			}()
		}
		close(start)
		wg.Wait()
		close(gateOpen)
		if err := x.app.gate.drain(context.Background()); err != nil {
			t.Fatalf("round %d drain: %v", round, err)
		}
		x.app.gate.resume()
		if got := maxInFlight.Load(); got > 1 {
			t.Fatalf("round %d: observed %d overlapping lookAtRoom calls for %s, want 1", round, got, botMeeting)
		}
	}
}

func TestRoomLooksScheduleInvariantsRapid(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		var app runtimeApp
		base := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
		now := base
		ids := []string{"rec-a", "rec-b", "rec-c"}

		// Reference model per recording id.
		inFlight := map[string]bool{}
		modelDue := map[string]time.Time{}

		steps := rapid.IntRange(1, 40).Draw(rt, "steps")
		for step := range steps {
			id := rapid.SampledFrom(ids).Draw(rt, "id")
			op := rapid.IntRange(0, 3).Draw(rt, "op")
			switch op {
			case 0: // Advance clock
				now = now.Add(time.Duration(rapid.IntRange(0, 30).Draw(rt, "advanceSec")) * time.Second)
			case 1: // Schedule lookAtRoomBy
				offset := time.Duration(rapid.IntRange(-10, 60).Draw(rt, "dueOffsetSec")) * time.Second
				at := now.Add(offset)
				app.lookAtRoomBy(id, at)
				if have, ok := modelDue[id]; !ok || at.Before(have) {
					modelDue[id] = at
				}
			case 2: // Claim due look
				got := app.looks.claim(id, now)
				due, hasDue := modelDue[id]
				want := hasDue && !now.Before(due) && !inFlight[id]
				if got != want {
					rt.Fatalf("step %d: claim(%s) = %v, want %v (inFlight=%v, due=%v, now=%v)", step, id, got, want, inFlight[id], due, now)
				}
				if got {
					inFlight[id] = true
					delete(modelDue, id)
				}
			case 3: // Finish in-flight look
				if !inFlight[id] {
					continue
				}
				var next time.Time
				if rapid.Bool().Draw(rt, "hasNext") {
					offset := time.Duration(rapid.IntRange(-5, 60).Draw(rt, "nextOffsetSec")) * time.Second
					next = now.Add(offset)
				}
				gotReKick := app.looks.finish(id, next, now)
				if !next.IsZero() {
					if have, ok := modelDue[id]; !ok || next.Before(have) {
						modelDue[id] = next
					}
				}
				delete(inFlight, id)
				due, hasDue := modelDue[id]
				wantReKick := hasDue && !now.Before(due)
				if gotReKick != wantReKick {
					rt.Fatalf("step %d: finish(%s) reKick = %v, want %v (due=%v, now=%v)", step, id, gotReKick, wantReKick, due, now)
				}
				// Whenever finish reports reKick, an immediate claim at now must succeed exclusively.
				if gotReKick {
					if !app.looks.claim(id, now) {
						rt.Fatalf("step %d: immediate claim after reKick failed for %s", step, id)
					}
					if app.looks.claim(id, now) {
						rt.Fatalf("step %d: second claim overlapped in-flight %s", step, id)
					}
					inFlight[id] = true
					delete(modelDue, id)
				}
			}
		}
	})
}
