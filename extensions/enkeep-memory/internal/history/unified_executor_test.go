package history

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/model"
)

// TestStructuralAdmissionExcludesBotsZeroOwnerGroupsAndShortFragments verifies
// purely structural pre-filtering (chat kind, owner speech in groups via RoleUser
// only—never display name or "me"—and visible body length) with zero keyword lists.
func TestStructuralAdmissionExcludesBotsZeroOwnerGroupsAndShortFragments(t *testing.T) {
	hs, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	kb := newFakeKB()
	q := hs.TypedQueue()

	longOwner := "09:00 我: We finished tuning the greenhouse ventilation louvers and verified the morning watering timer across all four cedar benches before noon."
	longSameNameStranger := "09:02 Alex Rivera: We finished tuning the greenhouse ventilation louvers and verified the morning watering timer across all four cedar benches before noon."
	longLiteralMe := "09:03 me: Posting the weekly schedule notes with room assignments, lab hours, and equipment checkout rules for the full building."
	longStranger := "09:05 Jordan Lee: Posting the automated neighborhood newsletter digest with weekly recycling hours, street sweeping schedules, and park notices."
	shortLine := "09:00 我: ok thanks"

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
	addChat("grp-same-name-stranger", "group", "2025-04-02", []string{longSameNameStranger, longLiteralMe})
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

	rep, err := RunExecute(context.Background(), ExecDeps{Store: hs, KB: kb, Queue: q, Config: cfg})
	if err != nil {
		t.Fatalf("RunExecute: %v", err)
	}
	if rep.SkippedStructural != 4 {
		t.Fatalf("SkippedStructural = %d, want 4 (bot + zero-owner group + same-name stranger group + short dm); rep=%+v", rep.SkippedStructural, rep)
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
	kb.metas["chat-pack"] = KBMeta{ID: "chat-pack", Kind: "dm"}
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
	kb.metas["chat-bisect"] = KBMeta{ID: "chat-bisect", Kind: "dm"}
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
	// M5: unreadable single day MUST NOT write an ExtractDoneRecord; only the 3 good days get done markers.
	if has, _ := hs.ExtractDone().Has(QueueKey("chat-bisect", "2025-04-03", "fp-3")); has {
		t.Fatal("M5: unreadable single day 2025-04-03 must NOT write an ExtractDoneRecord")
	}
	if dc, _ := hs.ExtractDone().Count(); dc != 3 {
		t.Fatalf("ExtractDone count = %d, want 3 (only the 3 good days)", dc)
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

// TestPackChatDaysSplitsAcrossMonthBoundary verifies that consecutive calendar
// days crossing a YYYY-MM boundary never merge into one batch, so every day's
// archive stays in its own monthly gzip file.
func TestPackChatDaysSplitsAcrossMonthBoundary(t *testing.T) {
	mk := func(day string) PackedDay {
		return PackedDay{
			Ranked: RankedQueueItem{Item: QueueItem{Chat: "chat-month", Day: day, Fingerprint: "fp-" + day}},
			Tokens: 200,
		}
	}
	batches := PackChatDays([]PackedDay{
		mk("2025-01-30"),
		mk("2025-01-31"),
		mk("2025-02-01"),
		mk("2025-02-02"),
	}, 8000, 90)
	if len(batches) != 2 {
		t.Fatalf("cross-month days must split into 2 batches, got %d", len(batches))
	}
	if len(batches[0].Days) != 2 || batches[0].Days[0].Ranked.Item.Day != "2025-01-30" || batches[0].Days[1].Ranked.Item.Day != "2025-01-31" {
		t.Fatalf("january batch mismatch: %+v", batches[0].Days)
	}
	if len(batches[1].Days) != 2 || batches[1].Days[0].Ranked.Item.Day != "2025-02-01" || batches[1].Days[1].Ranked.Item.Day != "2025-02-02" {
		t.Fatalf("february batch mismatch: %+v", batches[1].Days)
	}
}

// TestConsecutiveShortDMDaysAdmittedAfterPacking verifies that short DM days
// below DefaultMinAdmissionBytesDM individually are packed first and admitted
// when their combined batch body bytes reach the threshold, while lone short DM
// days and zero-owner group days are still excluded.
func TestConsecutiveShortDMDaysAdmittedAfterPacking(t *testing.T) {
	hs, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	kb := newFakeKB()
	q := hs.TypedQueue()

	addDay := func(chat, kind, day, line string) {
		lastAt, _ := time.Parse("2006-01-02T15:04:05Z", day+"T10:00:00Z")
		kb.mu.Lock()
		kb.metas[chat] = KBMeta{ID: chat, Name: chat, Kind: kind, Source: "synth-im", Messages: 1, LastAt: lastAt}
		kb.chats = append(kb.chats, KBChat{ID: chat, Source: "synth-im", Updated: lastAt})
		kb.mu.Unlock()
		kb.addDay(chat, day, []string{line}, "")
		if _, err := q.EnqueueIfNew(QueueItem{Chat: chat, Day: day, Fingerprint: "fp-" + chat + "-" + day, Era: EraHistory, Source: "synth-im", Batch: "short-dm"}); err != nil {
			t.Fatal(err)
		}
	}

	// 3 consecutive short DM days (~55 bytes each -> 165 bytes packed >= 120 threshold).
	addDay("dm-packed", "dm", "2025-04-01", "09:00 我: Checked greenhouse north vent sensor reading today.")
	addDay("dm-packed", "dm", "2025-04-02", "09:00 我: Checked greenhouse south vent sensor reading today.")
	addDay("dm-packed", "dm", "2025-04-03", "09:00 我: Checked greenhouse center bench watering valve today.")
	// 1 lone short DM day (~55 bytes < 120 threshold -> skipped after packing).
	addDay("dm-lone-short", "dm", "2025-04-04", "09:00 我: Checked greenhouse north vent sensor reading today.")
	// Zero-owner group with 2 long days -> still excluded pre-pack.
	addDay("grp-no-owner", "group", "2025-04-01", "09:00 Jordan: Posting a very long neighborhood digest with recycling schedules, park notices, and street cleaning timetables.")
	addDay("grp-no-owner", "group", "2025-04-02", "09:00 Jordan: Posting another long neighborhood digest with library hours, road work alerts, and community meeting dates.")

	caller := &fakeCaller{answer: `{"facts":[],"observations":[]}`}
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
	if rep.BatchesPacked != 1 || rep.ModelCalls != 1 || caller.calls.Load() != 1 {
		t.Fatalf("3 short DM days must pack into 1 admitted batch / 1 model call: rep=%+v calls=%d", rep, caller.calls.Load())
	}
	if rep.Processed != 3 || rep.Acked != 3 {
		t.Fatalf("Processed/Acked = %d/%d, want 3/3", rep.Processed, rep.Acked)
	}
	if rep.SkippedStructural != 3 {
		t.Fatalf("SkippedStructural = %d, want 3 (1 lone short DM + 2 zero-owner group days); rep=%+v", rep.SkippedStructural, rep)
	}
}

type transientErrorCaller struct {
	err   error
	calls atomic.Int32
}

func (c *transientErrorCaller) CallContract(_ context.Context, _ ContractRequest) (string, error) {
	c.calls.Add(1)
	return "", c.err
}

// TestTransientRateLimitErrorDoesNotBisect verifies that transient infrastructure
// errors (429/rate limit, 5xx, network timeout, ErrUnavailable) stop a multi-day
// batch immediately without triggering date bisection, leaving all days pending.
func TestTransientRateLimitErrorDoesNotBisect(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{name: "http_429_rate_limit", err: errors.New("429 rate_limit_error: upstream capacity busy")},
		{name: "http_503_server_error", err: errors.New("503 service unavailable")},
		{name: "model_unavailable", err: model.ErrUnavailable},
		{name: "network_timeout", err: errors.New("dial tcp: i/o timeout")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hs, err := Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			kb := newFakeKB()
			q := hs.TypedQueue()
			for i, d := range []string{"2025-04-01", "2025-04-02", "2025-04-03", "2025-04-04"} {
				kb.addDay("chat-rl", d, []string{
					"09:00 我: Detailed greenhouse journal note for " + d + " covering temperature readings, louver positions, and morning watering duration.",
				}, "")
				if _, err := q.EnqueueIfNew(QueueItem{Chat: "chat-rl", Day: d, Fingerprint: "fp-" + string(rune('1'+i)), Era: EraHistory, Batch: "rl"}); err != nil {
					t.Fatal(err)
				}
			}
			caller := &transientErrorCaller{err: tc.err}
			cfg := DefaultExecConfig()
			cfg.Mode = ModePilot
			cfg.Now = fixedClock()
			cfg.MemorySample = func() int64 { return 100 }
			cfg.Model = caller
			cfg.Sink = &memorySink{}
			cfg.Processor = newTestBatchProcessor()

			rep, err := RunExecute(context.Background(), ExecDeps{Store: hs, KB: kb, Queue: q, Config: cfg})
			if err != nil {
				t.Fatalf("RunExecute: %v", err)
			}
			if rep.BisectRetries != 0 {
				t.Fatalf("%s: transient error must NOT trigger bisect, got BisectRetries=%d", tc.name, rep.BisectRetries)
			}
			if caller.calls.Load() != 1 {
				t.Fatalf("%s: expected exactly 1 model call (no bisect fan-out), got %d", tc.name, caller.calls.Load())
			}
			if pending, _ := q.PendingCount(); pending != 4 {
				t.Fatalf("%s: all 4 days must stay pending, got %d", tc.name, pending)
			}
			if dc, _ := hs.ExtractDone().Count(); dc != 0 {
				t.Fatalf("%s: transient failure must not write done markers, got %d", tc.name, dc)
			}
			for _, oc := range rep.Outcomes {
				if oc.Status != "error" || oc.Outcome != OutcomeFailed {
					t.Fatalf("%s: unexpected outcome %+v, want status=error outcome=failed", tc.name, oc)
				}
			}
		})
	}
}

type failingCommitSink struct {
	memorySink
	commitErr error
}

func (s *failingCommitSink) CommitHistoryUnit(ctx context.Context, p *UnitProjection, mode RunMode) error {
	if s.commitErr != nil {
		return s.commitErr
	}
	return s.memorySink.CommitHistoryUnit(ctx, p, mode)
}

// TestSinkCommitBeforeDoneMarkerAndMidCrashIdempotency verifies that a sink
// commit failure never writes an ExtractDoneRecord, and that retrying after a
// failure succeeds cleanly without losing the day.
func TestSinkCommitBeforeDoneMarkerAndMidCrashIdempotency(t *testing.T) {
	hs, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	kb := newFakeKB()
	q := hs.TypedQueue()
	kb.addDay("chat-crash", "2025-04-01", []string{
		"09:00 我: Detailed greenhouse journal note covering north bench soil temperature, cedar frame inspection, louver alignment, and the complete morning watering schedule across all four beds.",
	}, "")
	it := QueueItem{Chat: "chat-crash", Day: "2025-04-01", Fingerprint: "fp-1", Era: EraHistory, Batch: "crash"}
	if _, err := q.EnqueueIfNew(it); err != nil {
		t.Fatal(err)
	}

	sink := &failingCommitSink{commitErr: errors.New("synthetic store write failure")}
	cfg := DefaultExecConfig()
	cfg.Mode = ModePilot
	cfg.Now = fixedClock()
	cfg.MemorySample = func() int64 { return 100 }
	cfg.Model = &fakeCaller{answer: synthEduAnswer}
	cfg.Sink = sink
	cfg.Processor = newTestBatchProcessor()

	rep1, err := RunExecute(context.Background(), ExecDeps{Store: hs, KB: kb, Queue: q, Config: cfg})
	if err != nil {
		t.Fatalf("first RunExecute: %v", err)
	}
	if rep1.DoneMarked != 0 || rep1.Committed != 0 || rep1.Acked != 0 {
		t.Fatalf("failed commit must NOT write done marker or ack: rep=%+v", rep1)
	}
	if dc, _ := hs.ExtractDone().Count(); dc != 0 {
		t.Fatalf("extract-done count after failed commit = %d, want 0", dc)
	}
	if pending, _ := q.PendingCount(); pending != 1 {
		t.Fatalf("pending count after failed commit = %d, want 1", pending)
	}

	// Retry once sink is healthy: commits, writes done marker, and acks cleanly.
	sink.commitErr = nil
	rep2, err := RunExecute(context.Background(), ExecDeps{Store: hs, KB: kb, Queue: q, Config: cfg})
	if err != nil {
		t.Fatalf("retry RunExecute: %v", err)
	}
	if rep2.Committed != 1 || rep2.DoneMarked != 1 || rep2.Acked != 1 {
		t.Fatalf("retry after sink recovery failed: rep=%+v", rep2)
	}
	if pending, _ := q.PendingCount(); pending != 0 {
		t.Fatalf("pending count after retry = %d, want 0", pending)
	}
}

type partialDayProcessor struct {
	testBatchProcessor
}

func (p partialDayProcessor) ExtractBatch(_ context.Context, req BatchExtractRequest) (*BatchExtractResult, error) {
	// Simulate single-day bounded SplitOn: lines 1..20 survived in one chunk,
	// while lines 21..40 were skipped due to refusal.
	raw := `{"facts":[{"kind":"fact","claim":"Bench 1 repaired on 2025-04-05.","when":"2025-04-05","evidence":[{"n":1,"quote":"Bench 1 repaired","speaker":"我"}]}],"observations":[]}`
	return &BatchExtractResult{
		Parts: []BatchPartOutput{
			{Part: "1-20", Prompt: "daily/21", Text: raw},
		},
		Entries: []*entry.Entry{
			{
				ID:    "partial-fact-1",
				Facet: entry.World,
				Grain: entry.Action,
				Text:  "Bench 1 repaired on 2025-04-05.",
				Evidence: []entry.Evidence{
					{Source: "S1", Ref: "chats/" + req.Chat, Day: req.Days[0].Item.Day, N: 1, Era: entry.EraHistory, Quote: "Bench 1 repaired"},
				},
			},
		},
		Facts:      1,
		ModelCalls: 2,
		SkippedRanges: []SkippedLineRange{
			{Start: 21, End: 40, Cause: model.SplitCauseRefused},
		},
	}, nil
}

// TestPartialDayCompletionRecordedCountedAndReplayed verifies that a single day
// with both surviving chunks and skipped line ranges is recorded explicitly as
// OutcomePartial (never silently complete), stores #p= part keys even for 1
// surviving chunk, is queryable via PartialRecords(), and replays via ReplayArchiveMonth.
func TestPartialDayCompletionRecordedCountedAndReplayed(t *testing.T) {
	hs, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	kb := newFakeKB()
	q := hs.TypedQueue()
	kb.addDay("chat-partial", "2025-04-05", []string{
		"09:00 我: Bench 1 repaired and calibrated along with greenhouse soil temperature sensors, louver hinges, and the complete morning irrigation timers across all beds.",
	}, "")
	it := QueueItem{Chat: "chat-partial", Day: "2025-04-05", Fingerprint: "fp-part", Era: EraHistory, Batch: "partial"}
	if _, err := q.EnqueueIfNew(it); err != nil {
		t.Fatal(err)
	}

	sink := &memorySink{}
	cfg := DefaultExecConfig()
	cfg.Mode = ModePilot
	cfg.Now = fixedClock()
	cfg.MemorySample = func() int64 { return 100 }
	cfg.Model = &fakeCaller{answer: `{}`}
	cfg.Sink = sink
	cfg.Processor = partialDayProcessor{}

	rep, err := RunExecute(context.Background(), ExecDeps{Store: hs, KB: kb, Queue: q, Config: cfg})
	if err != nil {
		t.Fatalf("RunExecute: %v", err)
	}
	if rep.Partial != 1 || rep.Processed != 0 || rep.Acked != 1 {
		t.Fatalf("partial day must increment Partial (not Processed) and ack: rep=%+v", rep)
	}
	if len(rep.Outcomes) != 1 || rep.Outcomes[0].Status != "partial" || rep.Outcomes[0].Outcome != OutcomePartial || len(rep.Outcomes[0].SkippedRanges) != 1 {
		t.Fatalf("unexpected partial outcome: %+v", rep.Outcomes)
	}
	if pending, _ := q.PendingCount(); pending != 0 {
		t.Fatalf("partial day must not retry infinitely: pending=%d", pending)
	}

	// Done marker records OutcomePartial, SkippedRanges, and the single surviving #p= part key.
	rec, ok, err := hs.ExtractDone().Latest(it.Chat, it.Day, it.Fingerprint)
	if err != nil || !ok {
		t.Fatalf("ExtractDone.Latest: ok=%v err=%v", ok, err)
	}
	if rec.EffectiveOutcome() != OutcomePartial || len(rec.SkippedRanges) != 1 || rec.SkippedRanges[0].Start != 21 || rec.SkippedRanges[0].End != 40 || rec.SkippedRanges[0].Cause != model.SplitCauseRefused {
		t.Fatalf("unexpected partial ExtractDoneRecord: %+v", rec)
	}
	// N7: legacy record with empty Outcome and non-empty SkippedRanges must decode as OutcomePartial.
	legacyPartial := ExtractDoneRecord{
		Key:           "k-legacy",
		SkippedRanges: []SkippedLineRange{{Start: 5, End: 10, Cause: model.SplitCauseRefused}},
	}
	if got := legacyPartial.EffectiveOutcome(); got != OutcomePartial {
		t.Fatalf("N7: empty Outcome with SkippedRanges decoded as %q, want %q", got, OutcomePartial)
	}
	// Also verify replaying a partial unit increments rep.Replayed cleanly.
	hsReplay, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	qReplay := hsReplay.TypedQueue()
	if _, err := qReplay.EnqueueIfNew(it); err != nil {
		t.Fatal(err)
	}
	// Seed shadow-mode partial archive + done marker, then replay in pilot mode.
	cfgShadow := cfg
	cfgShadow.Mode = ModeShadow
	cfgShadow.Sink = nil
	if _, err := RunExecute(context.Background(), ExecDeps{Store: hsReplay, KB: kb, Queue: qReplay, Config: cfgShadow}); err != nil {
		t.Fatalf("shadow partial run: %v", err)
	}
	cfgPilotReplay := cfg
	cfgPilotReplay.Mode = ModePilot
	cfgPilotReplay.Sink = &memorySink{}
	cfgPilotReplay.Model = &fakeCaller{err: errors.New("replay must not call model")}
	cfgPilotReplay.Processor = newTestBatchProcessor()
	repReplay, err := RunExecute(context.Background(), ExecDeps{Store: hsReplay, KB: kb, Queue: qReplay, Config: cfgPilotReplay})
	if err != nil {
		t.Fatalf("pilot replay of partial unit: %v", err)
	}
	if repReplay.Replayed != 1 || repReplay.Partial != 1 || repReplay.ModelCalls != 0 {
		t.Fatalf("replayed partial unit must count Replayed=1 Partial=1 ModelCalls=0, got %+v", repReplay)
	}
	wantPartKey := ArchivePartKey(rec.ArchiveKey, "1-20")
	if len(rec.Parts) != 1 || rec.Parts[0] != wantPartKey {
		t.Fatalf("single surviving chunk with Part!=\"\" must record Parts=[%q], got %v", wantPartKey, rec.Parts)
	}
	// Single archive-key implementation: ParseArchivePartKey and ArchiveBaseKey round-trip.
	base, part, hasPart := ParseArchivePartKey(wantPartKey)
	if !hasPart || base != rec.ArchiveKey || part != "1-20" || ArchiveBaseKey(wantPartKey) != rec.ArchiveKey {
		t.Fatalf("ParseArchivePartKey(%q) = (%q, %q, %v)", wantPartKey, base, part, hasPart)
	}

	// ReplayArchiveMonth groups #p= records under their base key cleanly.
	rrep, err := ReplayArchiveMonth(context.Background(), hs, "2025-04", ReplayOptions{
		AsOf:      "2026-12-05",
		KB:        kb,
		Processor: newTestBatchProcessor(),
	})
	if err != nil {
		t.Fatalf("ReplayArchiveMonth: %v", err)
	}
	if rrep.RawEntries != 1 || rrep.Projections != 1 || rrep.Entries != 1 {
		t.Fatalf("ReplayArchiveMonth failed to group #p= part archive: %+v", rrep)
	}
}

// TestReplayArchiveMonthGroupsMultiPartHashPAndPreservesLegacyInputVersion
// verifies two archive invariants:
//  1. Multiple #p= parts for one day group into a single ReplayArchiveMonth projection.
//  2. Replaying a legacy shadow marker with InputVersion=="" preserves InputVersion==""
//     when appending the pilot ExtractDoneRecord.
func TestReplayArchiveMonthGroupsMultiPartHashPAndPreservesLegacyInputVersion(t *testing.T) {
	hs, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	kb := newFakeKB()
	q := hs.TypedQueue()
	kb.addDay("chat-mp", "2025-04-10", []string{
		"09:00 我: Part one greenhouse update about north bench.",
		"10:00 我: Part two greenhouse update about south bench.",
	}, "")
	it := QueueItem{Chat: "chat-mp", Day: "2025-04-10", Fingerprint: "fp-mp", Era: EraHistory, Batch: "mp"}
	if _, err := q.EnqueueIfNew(it); err != nil {
		t.Fatal(err)
	}

	baseKey := ArchiveKeyFor(it.Chat, it.Day, it.Fingerprint)
	pk1 := ArchivePartKey(baseKey, "1/2")
	pk2 := ArchivePartKey(baseKey, "2/2")
	arch, err := hs.RawArchive()
	if err != nil {
		t.Fatal(err)
	}
	ans1 := `{"facts":[{"kind":"fact","claim":"North bench checked.","when":"2025-04-10","evidence":[{"n":1,"quote":"Part one greenhouse update","speaker":"我"}]}],"observations":[]}`
	ans2 := `{"facts":[{"kind":"fact","claim":"South bench checked.","when":"2025-04-10","evidence":[{"n":2,"quote":"Part two greenhouse update","speaker":"我"}]}],"observations":[]}`
	if err := arch.Append("2025-04", RawEntry{Key: pk1, Chat: it.Chat, Day: it.Day, Part: "1/2", At: "2025-04-10T12:00:00Z", Step: "daily", Prompt: "daily/19", Text: ans1}); err != nil {
		t.Fatal(err)
	}
	if err := arch.Append("2025-04", RawEntry{Key: pk2, Chat: it.Chat, Day: it.Day, Part: "2/2", At: "2025-04-10T12:00:01Z", Step: "daily", Prompt: "daily/19", Text: ans2}); err != nil {
		t.Fatal(err)
	}
	// Legacy shadow marker with empty InputVersion="".
	if err := hs.ExtractDone().Append(ExtractDoneRecord{
		Key: QueueKey(it.Chat, it.Day, it.Fingerprint), Chat: it.Chat, Day: it.Day,
		Fingerprint: it.Fingerprint, Mode: string(ModeShadow), Prompt: "daily/19",
		At: "2025-04-10T12:00:02Z", Month: "2025-04", ArchiveKey: baseKey,
		Parts: []string{pk1, pk2}, InputVersion: "",
	}); err != nil {
		t.Fatal(err)
	}

	// 1. ReplayArchiveMonth must merge pk1 and pk2 into 1 projection with 2 entries.
	rrep, err := ReplayArchiveMonth(context.Background(), hs, "2025-04", ReplayOptions{
		AsOf:      "2026-12-05",
		KB:        kb,
		Processor: newTestBatchProcessor(),
	})
	if err != nil {
		t.Fatalf("ReplayArchiveMonth: %v", err)
	}
	if rrep.RawEntries != 2 || rrep.Projections != 1 || rrep.Entries != 2 {
		t.Fatalf("multi-part #p= archive must replay as 1 projection with 2 entries, got %+v", rrep)
	}

	// 2. Pilot zero-model replay preserves empty InputVersion="".
	cfg := DefaultExecConfig()
	cfg.Mode = ModePilot
	cfg.Now = fixedClock()
	cfg.MemorySample = func() int64 { return 100 }
	cfg.Model = &fakeCaller{failIfCalled: true}
	cfg.Sink = &memorySink{}
	cfg.Processor = newTestBatchProcessor()
	erep, err := RunExecute(context.Background(), ExecDeps{Store: hs, KB: kb, Queue: q, Config: cfg})
	if err != nil {
		t.Fatalf("pilot replay RunExecute: %v", err)
	}
	if erep.ModelCalls != 0 || erep.Replayed != 1 || erep.Acked != 1 {
		t.Fatalf("unexpected pilot replay report: %+v", erep)
	}
	latest, ok, err := hs.ExtractDone().Latest(it.Chat, it.Day, it.Fingerprint)
	if err != nil || !ok {
		t.Fatalf("Latest done record: ok=%v err=%v", ok, err)
	}
	if latest.Mode != string(ModePilot) || latest.InputVersion != "" {
		t.Fatalf("legacy replay must preserve empty InputVersion=\"\", got mode=%q input_version=%q", latest.Mode, latest.InputVersion)
	}
}

// TestHistoryExecutorInputErrorGateway400AbortsAndN2BisectAnd429StopsRound verifies:
//   - N2: typed *model.InputError (HTTP 413) triggers multi-day bisection without
//     English substring matching.
//   - Supp 1: when gateway returns HTTP 400 (*model.InputError) on EVERY request
//     (zero round successes), the round stops cleanly with 0 days terminated (all
//     remain pending in queue).
//   - Rate limit: HTTP 429 (*model.RateLimitError) or model.ErrPaused stops the
//     entire round immediately so later chats make 0 model calls and stay pending.
func TestHistoryExecutorInputErrorGateway400AbortsAndN2BisectAnd429StopsRound(t *testing.T) {
	longLine := "09:00 我: Completed seasonal greenhouse louver hinge adjustment, bench moisture probe calibration, and winter water manifold inspection across all sections."

	t.Run("N2_typed_413_input_error_bisects_multiday_batch", func(t *testing.T) {
		hs, err := Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		kb := newFakeKB()
		kb.metas["dm-bisect"] = KBMeta{ID: "dm-bisect", Kind: "dm"}
		q := hs.TypedQueue()
		for _, day := range []string{"2025-04-01", "2025-04-02"} {
			kb.addDay("dm-bisect", day, []string{"09:00 我: Day " + day + " " + longLine[11:]}, "")
			if _, err := q.EnqueueIfNew(QueueItem{Chat: "dm-bisect", Day: day, Fingerprint: "fp-" + day, Era: EraHistory}); err != nil {
				t.Fatal(err)
			}
		}
		cfg := DefaultExecConfig()
		cfg.Mode = ModePilot
		cfg.Now = fixedClock()
		cfg.MemorySample = func() int64 { return 100 }
		cfg.Sink = &memorySink{}
		cfg.Processor = newTestBatchProcessor()
		cfg.Model = &funcCaller{fn: func(_ context.Context, req ContractRequest) (string, error) {
			if strings.Contains(req.UserJSON, "2025-04-01") && strings.Contains(req.UserJSON, "2025-04-02") {
				return "", &model.InputError{StatusCode: 413, Message: "payload oversized"}
			}
			return `{"facts":[{"kind":"fact","claim":"Bench inspected.","when":"2025-04-01","evidence":[{"n":1,"quote":"Completed seasonal greenhouse","speaker":"我"}]}],"observations":[]}`, nil
		}}

		rep, err := RunExecute(context.Background(), ExecDeps{Store: hs, KB: kb, Queue: q, Config: cfg})
		if err != nil {
			t.Fatalf("RunExecute: %v", err)
		}
		if rep.BisectRetries < 1 || rep.Processed != 2 || rep.Acked != 2 {
			t.Fatalf("N2: typed 413 InputError must bisect multi-day batch and process both days, got %+v", rep)
		}
	})

	t.Run("Supp1_gateway_all_400_aborts_round_with_zero_terminated_days", func(t *testing.T) {
		hs, err := Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		kb := newFakeKB()
		kb.metas["dm-400"] = KBMeta{ID: "dm-400", Kind: "dm"}
		kb.metas["dm-400-b"] = KBMeta{ID: "dm-400-b", Kind: "dm"}
		q := hs.TypedQueue()
		for _, day := range []string{"2025-04-01", "2025-04-02", "2025-04-03"} {
			kb.addDay("dm-400", day, []string{longLine}, "")
			if _, err := q.EnqueueIfNew(QueueItem{Chat: "dm-400", Day: day, Fingerprint: "fp-" + day, Era: EraHistory}); err != nil {
				t.Fatal(err)
			}
		}
		kb.addDay("dm-400-b", "2025-04-01", []string{longLine}, "")
		if _, err := q.EnqueueIfNew(QueueItem{Chat: "dm-400-b", Day: "2025-04-01", Fingerprint: "fp-b", Era: EraHistory}); err != nil {
			t.Fatal(err)
		}
		calledChats := map[string]int{}
		cfg := DefaultExecConfig()
		cfg.Mode = ModePilot
		cfg.MaxConcurrency = 1
		cfg.Now = fixedClock()
		cfg.MemorySample = func() int64 { return 100 }
		cfg.Sink = &memorySink{}
		cfg.Processor = newTestBatchProcessor()
		cfg.Model = &funcCaller{fn: func(_ context.Context, req ContractRequest) (string, error) {
			calledChats[req.Chat]++
			return "", &model.InputError{StatusCode: 400, Message: "gateway bad request"}
		}}

		rep, err := RunExecute(context.Background(), ExecDeps{Store: hs, KB: kb, Queue: q, Config: cfg})
		if err != nil {
			t.Fatalf("RunExecute: %v", err)
		}
		pending, err := q.PendingCount()
		if err != nil {
			t.Fatal(err)
		}
		if pending != 4 || rep.Acked != 0 || rep.SkippedUnreadable != 0 || rep.SkippedByRefusal != 0 || rep.DoneMarked != 0 {
			t.Fatalf("Supp 1: all-400 gateway must terminate 0 days and leave all 4 pending, got pending=%d rep=%+v", pending, rep)
		}
		if len(calledChats) != 1 {
			t.Fatalf("Supp 1: all-400 gateway with 0 successes must abort round before touching later chats, calledChats=%v", calledChats)
		}
	})

	t.Run("rate_limit_429_immediately_stops_remaining_batches", func(t *testing.T) {
		hs, err := Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		kb := newFakeKB()
		q := hs.TypedQueue()
		for _, chat := range []string{"dm-rl-1", "dm-rl-2", "dm-rl-3"} {
			kb.metas[chat] = KBMeta{ID: chat, Kind: "dm"}
			kb.addDay(chat, "2025-04-01", []string{longLine}, "")
			if _, err := q.EnqueueIfNew(QueueItem{Chat: chat, Day: "2025-04-01", Fingerprint: "fp-" + chat, Era: EraHistory}); err != nil {
				t.Fatal(err)
			}
		}
		calls := 0
		cfg := DefaultExecConfig()
		cfg.Mode = ModePilot
		cfg.MaxConcurrency = 1
		cfg.Now = fixedClock()
		cfg.MemorySample = func() int64 { return 100 }
		cfg.Sink = &memorySink{}
		cfg.Processor = newTestBatchProcessor()
		cfg.Model = &funcCaller{fn: func(context.Context, ContractRequest) (string, error) {
			calls++
			return "", &model.RateLimitError{StatusCode: 429, Message: "rate limit exceeded"}
		}}

		rep, err := RunExecute(context.Background(), ExecDeps{Store: hs, KB: kb, Queue: q, Config: cfg})
		if err != nil {
			t.Fatalf("RunExecute: %v", err)
		}
		if calls != 1 {
			t.Fatalf("HTTP 429 must immediately stop the round after 1 call, got %d calls (rep=%+v)", calls, rep)
		}
		if pending, _ := q.PendingCount(); pending != 3 {
			t.Fatalf("all 3 chats must stay pending after 429 stop, got %d", pending)
		}
	})
}

type funcCaller struct {
	fn func(context.Context, ContractRequest) (string, error)
}

func (f *funcCaller) CallContract(ctx context.Context, req ContractRequest) (string, error) {
	return f.fn(ctx, req)
}

// TestHistoryExecutorMetadataFailClosedRecordingsAndStarvationRotation verifies Fix 3, Supp 4, and Supp 5:
//   - Transient GetChatMeta errors do NOT process or Skip; they increment ExcludedByChatMetaError
//     and rotate behind healthy chats on the next round so healthy chats behind them are reached.
//   - ErrKBChatNotFound treats the chat as "group" (zero-owner skipped, not stuck forever).
//   - recordings/ sources bypass chats/<id> metadata and process cleanly.
func TestHistoryExecutorMetadataFailClosedRecordingsAndStarvationRotation(t *testing.T) {
	hs, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	kb := newFakeKB()
	q := hs.TypedQueue()
	longOwner := "09:00 我: Finished calibrating the north greenhouse misting nozzles, cedar drainage troughs, and morning valve schedules for the spring planting."
	longStranger := "09:00 Stranger: Neighborhood newsletter broadcast announcing community recycling schedules, street sweeping hours, and public park concert dates."

	// 2 chats with persistent transient metadata errors placed FIRST in queue (filling RankScanLimit=2).
	for _, bad := range []string{"chat-bad-1", "chat-bad-2"} {
		kb.getErr[bad] = errors.New("transient kb meta io timeout")
		kb.addDay(bad, "2025-04-01", []string{longStranger}, "")
		if _, err := q.EnqueueIfNew(QueueItem{Chat: bad, Day: "2025-04-01", Fingerprint: "fp-" + bad, Era: EraHistory}); err != nil {
			t.Fatal(err)
		}
	}
	// 1 chat with ErrKBChatNotFound and stranger-only lines -> treated as group -> skipped (not stuck!).
	kb.addDay("chat-missing-meta", "2025-04-01", []string{longStranger}, "")
	if _, err := q.EnqueueIfNew(QueueItem{Chat: "chat-missing-meta", Day: "2025-04-01", Fingerprint: "fp-mm", Era: EraHistory}); err != nil {
		t.Fatal(err)
	}
	// 1 recording source (no chats/<id> metadata; GetChatMeta would return ErrKBChatNotFound if called!).
	kb.addDay("recordings/rec-hist-1", "2025-04-01", []string{longOwner}, "")
	if _, err := q.EnqueueIfNew(QueueItem{Chat: "recordings/rec-hist-1", Day: "2025-04-01", Fingerprint: "fp-rec", Era: EraHistory, Source: "recordings"}); err != nil {
		t.Fatal(err)
	}
	// 1 healthy DM placed AFTER the failing chats.
	kb.metas["dm-healthy"] = KBMeta{ID: "dm-healthy", Kind: "dm"}
	kb.addDay("dm-healthy", "2025-04-01", []string{longOwner}, "")
	if _, err := q.EnqueueIfNew(QueueItem{Chat: "dm-healthy", Day: "2025-04-01", Fingerprint: "fp-ok", Era: EraHistory}); err != nil {
		t.Fatal(err)
	}

	cfg := DefaultExecConfig()
	cfg.Mode = ModePilot
	cfg.RankScanLimit = 2
	cfg.Now = fixedClock()
	cfg.MemorySample = func() int64 { return 100 }
	cfg.Sink = &memorySink{}
	cfg.Processor = newTestBatchProcessor()
	cfg.Model = &fakeCaller{answer: `{"facts":[{"kind":"fact","claim":"Misting nozzles calibrated.","when":"2025-04-01","evidence":[{"n":1,"quote":"Finished calibrating the north greenhouse","speaker":"我"}]}],"observations":[]}`}

	// Round 1: window hits chat-bad-1 and chat-bad-2 -> excluded with ExcludedByChatMetaError=2, NOT skipped!
	rep1, err := RunExecute(context.Background(), ExecDeps{Store: hs, KB: kb, Queue: q, Config: cfg})
	if err != nil {
		t.Fatalf("Round 1: %v", err)
	}
	if rep1.ExcludedByChatMetaError != 2 || rep1.Processed != 0 || rep1.SkippedStructural != 0 {
		t.Fatalf("Round 1 must fail closed on transient meta errors without skipping: %+v", rep1)
	}

	// Round 2 & 3: deferred bad chats rotate behind healthy chats so missing-meta, recordings/, and dm-healthy all complete!
	totalProcessed := 0
	totalStructSkipped := 0
	for round := 2; round <= 3; round++ {
		rep, err := RunExecute(context.Background(), ExecDeps{Store: hs, KB: kb, Queue: q, Config: cfg})
		if err != nil {
			t.Fatalf("Round %d: %v", round, err)
		}
		totalProcessed += rep.Processed
		totalStructSkipped += rep.SkippedStructural
	}
	if totalProcessed != 2 || totalStructSkipped != 1 {
		t.Fatalf("Supp 4+5: expected recordings/ + dm-healthy processed (2) and missing-meta zero-owner skipped (1), got processed=%d structSkipped=%d", totalProcessed, totalStructSkipped)
	}
	// Only the 2 transient-error chats should remain pending in queue.
	if pending, _ := q.PendingCount(); pending != 2 {
		t.Fatalf("only 2 transient-error chats should remain pending, got %d", pending)
	}
}

// TestHistoryExecutorPackBeforeCapAndShortDMFourConditions verifies Fix 5 and Supp 6:
//   - Fix 5: packing runs BEFORE MaxUnitsPerRun so 3 consecutive short DM days (55B each = 165B >= 120B)
//     pack into 1 whole batch even when MaxUnitsPerRun=2 (never split and permanently skipped).
//   - Supp 6a: short DM in the current unfinished calendar month stays pending (never skipped).
//   - Supp 6b: short tail in a finished month with an earlier full batch folds into the preceding batch.
//   - Supp 6c: short DM in a finished month with all days scanned and total <120B skips cleanly.
func TestHistoryExecutorPackBeforeCapAndShortDMFourConditions(t *testing.T) {
	shortLine := "09:00 我: Checked south greenhouse bench louver angle today." // ~50B body
	okAns := `{"facts":[{"kind":"fact","claim":"Louver checked.","when":"2025-04-01","evidence":[{"n":1,"quote":"Checked south greenhouse","speaker":"我"}]}],"observations":[]}`

	t.Run("Fix5_pack_before_cap_preserves_3_short_dm_days_under_cap_2", func(t *testing.T) {
		hs, err := Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		kb := newFakeKB()
		kb.metas["dm-pack3"] = KBMeta{ID: "dm-pack3", Kind: "dm"}
		q := hs.TypedQueue()
		for _, day := range []string{"2025-04-01", "2025-04-02", "2025-04-03"} {
			kb.addDay("dm-pack3", day, []string{shortLine}, "")
			if _, err := q.EnqueueIfNew(QueueItem{Chat: "dm-pack3", Day: day, Fingerprint: "fp-" + day, Era: EraHistory}); err != nil {
				t.Fatal(err)
			}
		}
		cfg := DefaultExecConfig()
		cfg.Mode = ModePilot
		cfg.MaxUnitsPerRun = 2
		cfg.Now = fixedClock()
		cfg.MemorySample = func() int64 { return 100 }
		cfg.Sink = &memorySink{}
		cfg.Processor = newTestBatchProcessor()
		cfg.Model = &fakeCaller{answer: okAns}

		rep, err := RunExecute(context.Background(), ExecDeps{Store: hs, KB: kb, Queue: q, Config: cfg})
		if err != nil {
			t.Fatalf("RunExecute: %v", err)
		}
		if rep.BatchesPacked != 1 || rep.Processed != 3 || rep.SkippedStructural != 0 {
			t.Fatalf("Fix 5: 3 short DM days must pack into 1 batch before cap=2, got %+v", rep)
		}
	})

	t.Run("Supp6a_current_unfinished_month_short_dm_not_terminated", func(t *testing.T) {
		hs, err := Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		kb := newFakeKB()
		kb.metas["dm-cur"] = KBMeta{ID: "dm-cur", Kind: "dm"}
		q := hs.TypedQueue()
		// fixedClock() is 2026-12-05 -> 2026-12 is the current unfinished month.
		kb.addDay("dm-cur", "2026-12-03", []string{shortLine}, "")
		if _, err := q.EnqueueIfNew(QueueItem{Chat: "dm-cur", Day: "2026-12-03", Fingerprint: "fp-cur", Era: EraHistory}); err != nil {
			t.Fatal(err)
		}
		cfg := DefaultExecConfig()
		cfg.Mode = ModePilot
		cfg.Now = fixedClock()
		cfg.MemorySample = func() int64 { return 100 }
		cfg.Sink = &memorySink{}
		cfg.Processor = newTestBatchProcessor()
		cfg.Model = &fakeCaller{failIfCalled: true}

		rep, err := RunExecute(context.Background(), ExecDeps{Store: hs, KB: kb, Queue: q, Config: cfg})
		if err != nil {
			t.Fatalf("RunExecute: %v", err)
		}
		if pending, _ := q.PendingCount(); pending != 1 || rep.SkippedStructural != 0 {
			t.Fatalf("Supp 6a: unfinished-month short DM must stay pending and never skip, got pending=%d rep=%+v", pending, rep)
		}
	})

	t.Run("Supp6b_short_tail_merges_into_preceding_same_month_batch", func(t *testing.T) {
		hs, err := Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		kb := newFakeKB()
		kb.metas["dm-tail"] = KBMeta{ID: "dm-tail", Kind: "dm"}
		q := hs.TypedQueue()
		longDay := "09:00 我: " + strings.Repeat("Recorded seasonal greenhouse louver calibration notes across cedar beds one through four. ", 3)
		kb.addDay("dm-tail", "2025-04-01", []string{longDay}, "")
		kb.addDay("dm-tail", "2025-04-20", []string{shortLine}, "")
		if _, err := q.EnqueueIfNew(QueueItem{Chat: "dm-tail", Day: "2025-04-01", Fingerprint: "fp-d1", Era: EraHistory}); err != nil {
			t.Fatal(err)
		}
		if _, err := q.EnqueueIfNew(QueueItem{Chat: "dm-tail", Day: "2025-04-20", Fingerprint: "fp-d2", Era: EraHistory}); err != nil {
			t.Fatal(err)
		}
		cfg := DefaultExecConfig()
		cfg.Mode = ModePilot
		cfg.PackMaxSpanDays = 7 // Forces PackChatDays to split 04-01 and 04-20 into 2 batches; short tail must fold back into batch 1!
		cfg.Now = fixedClock()
		cfg.MemorySample = func() int64 { return 100 }
		cfg.Sink = &memorySink{}
		cfg.Processor = newTestBatchProcessor()
		cfg.Model = &fakeCaller{answer: okAns}

		rep, err := RunExecute(context.Background(), ExecDeps{Store: hs, KB: kb, Queue: q, Config: cfg})
		if err != nil {
			t.Fatalf("RunExecute: %v", err)
		}
		if rep.BatchesPacked != 1 || rep.Processed != 2 || rep.SkippedStructural != 0 {
			t.Fatalf("Supp 6b: short tail must fold into preceding same-month batch instead of skipping, got %+v", rep)
		}
	})

	t.Run("Supp6c_finished_month_complete_short_dm_skips_cleanly", func(t *testing.T) {
		hs, err := Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		kb := newFakeKB()
		kb.metas["dm-tiny"] = KBMeta{ID: "dm-tiny", Kind: "dm"}
		q := hs.TypedQueue()
		kb.addDay("dm-tiny", "2025-04-10", []string{shortLine}, "")
		if _, err := q.EnqueueIfNew(QueueItem{Chat: "dm-tiny", Day: "2025-04-10", Fingerprint: "fp-tiny", Era: EraHistory}); err != nil {
			t.Fatal(err)
		}
		cfg := DefaultExecConfig()
		cfg.Mode = ModePilot
		cfg.Now = fixedClock()
		cfg.MemorySample = func() int64 { return 100 }
		cfg.Sink = &memorySink{}
		cfg.Processor = newTestBatchProcessor()
		cfg.Model = &fakeCaller{failIfCalled: true}

		rep, err := RunExecute(context.Background(), ExecDeps{Store: hs, KB: kb, Queue: q, Config: cfg})
		if err != nil {
			t.Fatalf("RunExecute: %v", err)
		}
		if pending, _ := q.PendingCount(); pending != 0 || rep.SkippedStructural != 1 {
			t.Fatalf("Supp 6c: finished-month single short DM with all days seen must skip cleanly, got pending=%d rep=%+v", pending, rep)
		}
	})
}
