package history

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestStructuralAdmissionExcludesBotsZeroOwnerGroupsAndShortFragments verifies
// purely structural pre-filtering (chat kind, owner speech in groups, visible body
// length) with zero keyword lists or chat special-cases.
func TestStructuralAdmissionExcludesBotsZeroOwnerGroupsAndShortFragments(t *testing.T) {
	hs, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	kb := newFakeKB()
	q := hs.TypedQueue()

	longOwner := "09:00 Alex Rivera: We finished tuning the greenhouse ventilation louvers and verified the morning watering timer across all four cedar benches before noon."
	longStranger := "09:05 Jordan Lee: Posting the automated neighborhood newsletter digest with weekly recycling hours, street sweeping schedules, and park notices."
	shortLine := "09:00 Alex Rivera: ok thanks"

	addChat := func(id, kind, day string, lines []string) QueueItem {
		lastAt, _ := time.Parse("2006-01-02T15:04:05Z", day+"T10:00:00Z")
		kb.mu.Lock()
		kb.metas[id] = KBMeta{ID: id, Name: "Chat " + id, Kind: kind, Source: "synth-im", Messages: int64(len(lines)), LastAt: lastAt}
		kb.chats = append(kb.chats, KBChat{ID: id, Source: "synth-im", Updated: lastAt})
		kb.mu.Unlock()
		kb.addDay(id, day, lines, "")
		it := QueueItem{Chat: id, Day: day, Fingerprint: "fp-" + id, Era: EraHistory, Source: "synth-im", Batch: "adm-test"}
		if _, err := q.EnqueueIfNew(it); err != nil {
			t.Fatal(err)
		}
		return it
	}

	addChat("bot-alerts", "bot", "2025-04-01", []string{longOwner, longStranger})
	addChat("grp-no-owner", "group", "2025-04-02", []string{longStranger, longStranger})
	addChat("grp-with-owner", "group", "2025-04-03", []string{longStranger, longOwner})
	addChat("dm-short", "dm", "2025-04-04", []string{shortLine})
	addChat("dm-ok", "dm", "2025-04-05", []string{longOwner})

	caller := &fakeCaller{answer: `{"facts":[],"observations":[]}`}
	sink := &memorySink{}
	cfg := DefaultExecConfig() // Admission enabled by default!
	cfg.Mode = ModePilot
	cfg.Now = fixedClock()
	cfg.MemorySample = func() int64 { return 100 }
	cfg.Model = caller
	cfg.Sink = sink
	cfg.Processor = newTestBatchProcessor()
	cfg.Admission.OwnerNames = []string{"Alex Rivera"}

	rep, err := RunExecute(context.Background(), ExecDeps{Store: hs, KB: kb, Queue: q, Config: cfg})
	if err != nil {
		t.Fatalf("RunExecute: %v", err)
	}
	if rep.SkippedStructural != 3 {
		t.Fatalf("SkippedStructural = %d, want 3 (bot + zero-owner group + short dm); rep=%+v", rep.SkippedStructural, rep)
	}
	if rep.ModelCalls != 2 || caller.calls.Load() != 2 {
		t.Fatalf("ModelCalls = %d/%d, want 2 (grp-with-owner + dm-ok)", rep.ModelCalls, caller.calls.Load())
	}
	if rep.Processed != 2 || rep.Acked != 2 {
		t.Fatalf("Processed/Acked = %d/%d, want 2/2", rep.Processed, rep.Acked)
	}
	if pending, _ := q.Pending(); len(pending) != 0 {
		t.Fatalf("pending queue = %d, want 0 (all structurally excluded items skipped cleanly)", len(pending))
	}
}

// TestMultiDayPackingSharedArchiveAndSingleDayAppendedInvalidation verifies:
//  1. Consecutive days of the same chat pack into a single model call.
//  2. Each day gets its own ExtractDoneRecord pointing to the shared archive.
//  3. Zero-model pilot replay commits all packed days with 0 model calls.
//  4. Modifying one day (DayAppended -> new fingerprint) re-extracts ONLY that day.
func TestMultiDayPackingSharedArchiveAndSingleDayAppendedInvalidation(t *testing.T) {
	hs, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	kb := newFakeKB()
	q := hs.TypedQueue()

	days := []string{"2025-04-01", "2025-04-02", "2025-04-03", "2025-04-04"}
	for i, d := range days {
		kb.addDay("chat-pack", d, []string{
			"09:00 Me: Synthetic log entry for day " + d + " covering greenhouse bench checks, moisture readings, and morning watering schedule details.",
		}, "")
		it := QueueItem{Chat: "chat-pack", Day: d, Fingerprint: "fp-" + string(rune('1'+i)), Era: EraHistory, Batch: "pack-test"}
		if _, err := q.EnqueueIfNew(it); err != nil {
			t.Fatal(err)
		}
	}

	batchAnswer := `{
	  "facts": [
	    {"kind":"fact","claim":"Bench 1 inspected on 2025-04-01.","when":"2025-04-01","evidence":[{"n":1,"quote":"Synthetic log entry for day 2025-04-01","speaker":"Me"}]},
	    {"kind":"fact","claim":"Bench 4 inspected on 2025-04-04.","when":"2025-04-04","evidence":[{"n":4,"quote":"Synthetic log entry for day 2025-04-04","speaker":"Me"}]}
	  ],
	  "observations": []
	}`
	caller := &fakeCaller{answer: batchAnswer}
	cfg := DefaultExecConfig()
	cfg.Mode = ModeShadow
	cfg.Now = fixedClock()
	cfg.MemorySample = func() int64 { return 100 }
	cfg.Model = caller
	cfg.Processor = newTestBatchProcessor()

	rep1, err := RunExecute(context.Background(), ExecDeps{Store: hs, KB: kb, Queue: q, Config: cfg})
	if err != nil {
		t.Fatalf("shadow RunExecute: %v", err)
	}
	if rep1.BatchesPacked != 1 || rep1.ModelCalls != 1 || caller.calls.Load() != 1 {
		t.Fatalf("4 days of same chat must pack into 1 batch / 1 model call: rep=%+v calls=%d", rep1, caller.calls.Load())
	}
	if rep1.DoneMarked != 4 || rep1.Archived != 1 || rep1.Shadow != 4 {
		t.Fatalf("expected 4 per-day done markers and 1 shared archive: rep=%+v", rep1)
	}
	// Verify every day has its own done marker with BatchDays populated.
	for i, d := range days {
		rec, ok, derr := hs.ExtractDone().Latest("chat-pack", d, "fp-"+string(rune('1'+i)))
		if derr != nil || !ok {
			t.Fatalf("missing done marker for %s: ok=%v err=%v", d, ok, derr)
		}
		if len(rec.BatchDays) != 4 || rec.InputVersion != HistoryInputVersion {
			t.Fatalf("done marker %s missing batch metadata: %+v", d, rec)
		}
	}

	// Zero-model pilot replay of all 4 days.
	sink := &memorySink{}
	replayCaller := &fakeCaller{failIfCalled: true}
	cfg2 := DefaultExecConfig()
	cfg2.Mode = ModePilot
	cfg2.Now = fixedClock()
	cfg2.MemorySample = func() int64 { return 100 }
	cfg2.Model = replayCaller
	cfg2.Sink = sink
	cfg2.Processor = newTestBatchProcessor()

	rep2, err := RunExecute(context.Background(), ExecDeps{Store: hs, KB: kb, Queue: q, Config: cfg2})
	if err != nil {
		t.Fatalf("pilot replay RunExecute: %v", err)
	}
	if rep2.ModelCalls != 0 || rep2.Replayed != 4 || rep2.Acked != 4 {
		t.Fatalf("pilot replay must replay all 4 days with 0 model calls: rep=%+v", rep2)
	}
	// Check original per-day line numbers (NOT composite N=4!).
	commits := sink.snapshot()
	if len(commits) != 1 || len(commits[0].Entries) != 2 {
		t.Fatalf("expected 1 batch commit with 2 facts, got %+v", commits)
	}
	if commits[0].Entries[1].Evidence[0].Day != "2025-04-04" || commits[0].Entries[1].Evidence[0].N != 1 {
		t.Fatalf("day4 evidence must remap to original (2025-04-04, N=1), got %+v", commits[0].Entries[1].Evidence[0])
	}

	// DayAppended on 2025-04-03 only (new fingerprint) -> re-extracts ONLY 2025-04-03.
	if _, _, err := q.EnqueueSuperseding(QueueItem{
		Chat: "chat-pack", Day: "2025-04-03", Fingerprint: "fp-3-appended", Era: EraHistory, Batch: "append-test",
	}); err != nil {
		t.Fatal(err)
	}
	singleCaller := &fakeCaller{answer: `{"facts":[],"observations":[]}`}
	cfg2.Model = singleCaller
	rep3, err := RunExecute(context.Background(), ExecDeps{Store: hs, KB: kb, Queue: q, Config: cfg2})
	if err != nil {
		t.Fatalf("day-appended RunExecute: %v", err)
	}
	if rep3.ModelCalls != 1 || rep3.Processed != 1 || rep3.Acked != 1 {
		t.Fatalf("DayAppended must re-extract only the 1 changed day: rep=%+v", rep3)
	}
}

type bisectFakeCaller struct {
	calls atomic.Int32
}

func (b *bisectFakeCaller) CallContract(_ context.Context, req ContractRequest) (string, error) {
	b.calls.Add(1)
	if strings.Contains(req.UserJSON, "POISON-DAY-3") {
		return `{"facts": "broken-not-an-array"`, nil
	}
	return `{"facts":[],"observations":[]}`, nil
}

// TestMultiDayDateBisectRetryAndBoundedSingleDaySkip verifies that a packed
// 4-day batch containing one unreadable day bisects by date until the bad single
// day is isolated and skipped with SkipReasonUnreadableExhausted while the 3 good
// days succeed cleanly in bounded model calls.
func TestMultiDayDateBisectRetryAndBoundedSingleDaySkip(t *testing.T) {
	hs, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	kb := newFakeKB()
	q := hs.TypedQueue()

	days := []string{"2025-04-01", "2025-04-02", "2025-04-03", "2025-04-04"}
	for i, d := range days {
		body := "09:00 Me: Normal detailed greenhouse journal note for " + d + " covering temperature checks, ventilation timing, and watering logs."
		if d == "2025-04-03" {
			body = "09:00 Me: POISON-DAY-3 detailed greenhouse journal note for " + d + " covering temperature checks, ventilation timing, and watering logs."
		}
		kb.addDay("chat-bisect", d, []string{body}, "")
		if _, err := q.EnqueueIfNew(QueueItem{Chat: "chat-bisect", Day: d, Fingerprint: "fp-" + string(rune('1'+i)), Era: EraHistory, Batch: "bisect"}); err != nil {
			t.Fatal(err)
		}
	}

	caller := &bisectFakeCaller{}
	sink := &memorySink{}
	cfg := DefaultExecConfig()
	cfg.Mode = ModePilot
	cfg.Now = fixedClock()
	cfg.MemorySample = func() int64 { return 100 }
	cfg.Model = caller
	cfg.Sink = sink
	cfg.Processor = newTestBatchProcessor()

	rep, err := RunExecute(context.Background(), ExecDeps{Store: hs, KB: kb, Queue: q, Config: cfg})
	if err != nil {
		t.Fatalf("RunExecute: %v", err)
	}
	if rep.BisectRetries < 2 {
		t.Fatalf("expected date-bisect retries >= 2, got %d (rep=%+v)", rep.BisectRetries, rep)
	}
	if rep.Processed != 3 || rep.Acked != 3 {
		t.Fatalf("expected 3 healthy days processed/acked, got processed=%d acked=%d (rep=%+v)", rep.Processed, rep.Acked, rep)
	}
	if rep.SkippedUnreadable != 1 {
		t.Fatalf("expected 1 unreadable single day skipped, got %d (rep=%+v)", rep.SkippedUnreadable, rep)
	}
	// Bounded calls: [1..4] fail -> [1..2] ok + [3..4] fail -> [3] fail(skip) + [4] ok = 5 calls total.
	if got := caller.calls.Load(); got != 5 {
		t.Fatalf("bounded bisect model calls = %d, want 5", got)
	}
	if pending, _ := q.Pending(); len(pending) != 0 {
		t.Fatalf("pending queue must be empty after bisect + skip, got %d", len(pending))
	}
}

// TestMissingDaySkipIsNotPermanentAndReappearanceProcessesOnce verifies Supervisor
// Addition 1: a queued day whose KB file is absent (ErrDayNotFound) is skipped
// without error and clears dayfp; if the day file later reappears (even with the
// exact same content/fingerprint, e.g. after timezone rezone), discovery re-enqueues
// it and execution processes it once and only once.
func TestMissingDaySkipIsNotPermanentAndReappearanceProcessesOnce(t *testing.T) {
	hs, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	kb := newFakeKB()
	now := time.Date(2026, 12, 5, 2, 0, 0, 0, time.UTC)
	dayLine := "09:00 Me: Reappearing synthetic journal note covering bench maintenance, watering schedules, and seasonal greenhouse inventory checks."

	// 1. Initial discovery sees chat-rezone with day 2025-04-02 and enqueues it.
	rezoneAt := time.Date(2025, 4, 2, 9, 0, 0, 0, time.UTC)
	kb.addDay("chat-rezone", "2025-04-02", []string{dayLine}, "")
	kb.mu.Lock()
	kb.metas["chat-rezone"] = KBMeta{ID: "chat-rezone", Name: "Rezone Chat", Kind: "dm", Source: "synth-im", Messages: 1, LastAt: rezoneAt}
	kb.chats = []KBChat{{ID: "chat-rezone", Source: "synth-im", Updated: rezoneAt}}
	kb.mu.Unlock()

	dcfg := DiscoverConfig{Horizon: "2026-03-01", Now: now}
	drep1, err := RunDiscover(context.Background(), DiscoverDeps{Store: hs, KB: kb, Config: dcfg})
	if err != nil {
		t.Fatalf("discover 1: %v", err)
	}
	if drep1.Enqueued != 1 {
		t.Fatalf("discover 1 enqueued = %d, want 1", drep1.Enqueued)
	}

	// 2. Day file disappears before execution (e.g. timezone shift moves it temporarily).
	kb.mu.Lock()
	delete(kb.days["chat-rezone"], "2025-04-02")
	kb.metas["chat-rezone"] = KBMeta{ID: "chat-rezone", Name: "Rezone Chat", Kind: "dm", Source: "synth-im", Messages: 0, LastAt: rezoneAt}
	kb.mu.Unlock()

	caller := &fakeCaller{answer: `{"facts":[],"observations":[]}`}
	sink := &memorySink{}
	ecfg := DefaultExecConfig()
	ecfg.Mode = ModePilot
	ecfg.Now = func() time.Time { return now }
	ecfg.MemorySample = func() int64 { return 100 }
	ecfg.Model = caller
	ecfg.Sink = sink
	ecfg.Processor = newTestBatchProcessor()

	erep1, err := RunExecute(context.Background(), ExecDeps{Store: hs, KB: kb, Config: ecfg})
	if err != nil {
		t.Fatalf("execute while missing: %v", err)
	}
	if erep1.SkippedDayNotFound != 1 || len(erep1.Errors) != 0 || caller.calls.Load() != 0 {
		t.Fatalf("missing day must skip cleanly with 0 errors/calls: rep=%+v calls=%d", erep1, caller.calls.Load())
	}
	if pending, _ := hs.TypedQueue().Pending(); len(pending) != 0 {
		t.Fatalf("pending queue after missing-day skip = %d, want 0", len(pending))
	}
	if dc, _ := hs.ExtractDone().Count(); dc != 0 {
		t.Fatalf("missing day must not write extract-done marker, got %d", dc)
	}

	// 3. Day file later reappears with the EXACT SAME content (same fingerprint!).
	rezoneAt2 := time.Date(2025, 4, 2, 9, 5, 0, 0, time.UTC)
	kb.addDay("chat-rezone", "2025-04-02", []string{dayLine}, "")
	kb.mu.Lock()
	kb.metas["chat-rezone"] = KBMeta{ID: "chat-rezone", Name: "Rezone Chat", Kind: "dm", Source: "synth-im", Messages: 2, LastAt: rezoneAt2}
	kb.chats = []KBChat{{ID: "chat-rezone", Source: "synth-im", Updated: rezoneAt2}}
	kb.mu.Unlock()

	drep2, err := RunDiscover(context.Background(), DiscoverDeps{Store: hs, KB: kb, Config: dcfg})
	if err != nil {
		t.Fatalf("discover 2: %v", err)
	}
	if drep2.Enqueued != 1 {
		t.Fatalf("reappeared day must re-enqueue after non-permanent skip: discover2=%+v", drep2)
	}

	// Running discover again before execute must NOT duplicate.
	drep3, err := RunDiscover(context.Background(), DiscoverDeps{Store: hs, KB: kb, Config: dcfg})
	if err != nil {
		t.Fatalf("discover 3: %v", err)
	}
	if drep3.Enqueued != 0 {
		t.Fatalf("repeat discover must not re-enqueue unchanged day: %+v", drep3)
	}

	// 4. Execute processes the reappeared day ONCE.
	erep2, err := RunExecute(context.Background(), ExecDeps{Store: hs, KB: kb, Config: ecfg})
	if err != nil {
		t.Fatalf("execute after reappearance: %v", err)
	}
	if erep2.Processed != 1 || erep2.Acked != 1 || caller.calls.Load() != 1 {
		t.Fatalf("reappeared day must process once: rep=%+v calls=%d", erep2, caller.calls.Load())
	}

	// 5. Subsequent discover + execute is a no-op (processed once and ONLY once).
	drep4, err := RunDiscover(context.Background(), DiscoverDeps{Store: hs, KB: kb, Config: dcfg})
	if err != nil {
		t.Fatalf("discover 4: %v", err)
	}
	erep3, err := RunExecute(context.Background(), ExecDeps{Store: hs, KB: kb, Config: ecfg})
	if err != nil {
		t.Fatalf("execute 3: %v", err)
	}
	if drep4.Enqueued != 0 || erep3.ModelCalls != 0 || caller.calls.Load() != 1 {
		t.Fatalf("must be processed once and only once: drep4=%+v erep3=%+v calls=%d", drep4, erep3, caller.calls.Load())
	}
}

// TestPackChatDaysRespectsTokenAndSpanCaps checks the greedy packer boundaries.
func TestPackChatDaysRespectsTokenAndSpanCaps(t *testing.T) {
	mk := func(chat, day string, tokens int) PackedDay {
		return PackedDay{
			Ranked: RankedQueueItem{Item: QueueItem{Chat: chat, Day: day, Fingerprint: "fp-" + day}},
			Tokens: tokens,
		}
	}
	// Days 100 days apart (>90d span) must split; days within token & span cap merge.
	days := []PackedDay{
		mk("chat-a", "2025-01-01", 1000),
		mk("chat-a", "2025-01-10", 2000),
		mk("chat-a", "2025-05-01", 1000), // >90d from 2025-01-01
		mk("chat-b", "2025-01-05", 9000), // >8000 single day -> own 1-day batch
		mk("chat-b", "2025-01-06", 500),
	}
	batches := PackChatDays(days, 8000, 90)
	if len(batches) != 4 {
		b, _ := json.Marshal(batches)
		t.Fatalf("batches len = %d, want 4: %s", len(batches), b)
	}
	if len(batches[0].Days) != 2 || len(batches[1].Days) != 1 || len(batches[2].Days) != 1 || len(batches[3].Days) != 1 {
		t.Fatalf("unexpected batch sizes: %d, %d, %d, %d", len(batches[0].Days), len(batches[1].Days), len(batches[2].Days), len(batches[3].Days))
	}
}
