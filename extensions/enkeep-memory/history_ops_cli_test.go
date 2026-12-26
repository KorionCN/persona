package main

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/curate"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/history"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/norm"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/store"
)

// TestHistoryReplayDryRunApplyIdempotentAndOneStepUndo verifies zero-model archive
// replay: default dry-run counts without writing, -apply writes via Curator.Observe
// while protecting live/deleted/user-edited entries, repeated -apply is idempotent,
// and -undo restores pre-write state in one step.
func TestHistoryReplayDryRunApplyIdempotentAndOneStepUndo(t *testing.T) {
	dir := t.TempDir()
	kbDir := filepath.Join(dir, "kb")
	chatDir := filepath.Join(kbDir, "chats", "dm-replay", "messages")
	if err := os.MkdirAll(chatDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(kbDir, "owner.json"), []byte(`{"name":"Alex Rivera"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(kbDir, "chats", "dm-replay", "meta.json"),
		[]byte(`{"source":"openwechat","kind":"dm","name":"Morgan Lin","messages":4,"last_at":"2025-05-10T10:00:00Z"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	dayBody := "" +
		"- 09:00 " + norm.Me + ": We switched the greenhouse heater fuel delivery to Harbor Supply on 2025-05-10.\n" +
		"- 09:05 " + norm.Me + ": The north orchard gate uses keypad code schedule updates every spring season.\n" +
		"- 09:10 " + norm.Me + ": The old storage shed roof warranty expired on 2025-05-10.\n" +
		"- 09:15 " + norm.Me + ": The potting bench lamp uses warm LED bulbs for early morning seedlings.\n"
	if err := os.WriteFile(filepath.Join(chatDir, "2025-05-10.md"), []byte(dayBody), 0o600); err != nil {
		t.Fatal(err)
	}

	rawAns := `{
	  "summary": [],
	  "facts": [
	    {
	      "kind": "status",
	      "claim": "We switched the greenhouse heater fuel delivery to Harbor Supply on 2025-05-10.",
	      "about": "Harbor Supply",
	      "when": "2025-05-10",
	      "domain": "life",
	      "confidence": "high",
	      "moment": "kb_lookup",
	      "impact": "Order greenhouse heater fuel refills through Harbor Supply.",
	      "impact_object": "Harbor Supply",
	      "evidence": [{"n": 1, "quote": "switched the greenhouse heater fuel delivery to Harbor Supply on 2025-05-10"}]
	    },
	    {
	      "kind": "status",
	      "claim": "The north orchard gate uses keypad code schedule updates every spring season.",
	      "about": "north orchard gate",
	      "when": "2025-05-10",
	      "domain": "life",
	      "confidence": "high",
	      "moment": "kb_lookup",
	      "impact": "Update north orchard gate keypad codes each spring season.",
	      "impact_object": "north orchard gate",
	      "evidence": [{"n": 2, "quote": "north orchard gate uses keypad code schedule updates every spring season"}]
	    },
	    {
	      "kind": "status",
	      "claim": "The old storage shed roof warranty expired on 2025-05-10.",
	      "about": "storage shed",
	      "when": "2025-05-10",
	      "domain": "life",
	      "confidence": "high",
	      "moment": "kb_lookup",
	      "impact": "Budget storage shed roof repairs without warranty coverage.",
	      "impact_object": "storage shed",
	      "evidence": [{"n": 3, "quote": "old storage shed roof warranty expired on 2025-05-10"}]
	    },
	    {
	      "kind": "status",
	      "claim": "The potting bench lamp uses warm LED bulbs for early morning seedlings.",
	      "about": "potting bench lamp",
	      "when": "2025-05-10",
	      "domain": "life",
	      "confidence": "high",
	      "moment": "kb_lookup",
	      "impact": "Stock spare warm LED bulbs for the potting bench lamp.",
	      "impact_object": "potting bench lamp",
	      "evidence": [{"n": 4, "quote": "potting bench lamp uses warm LED bulbs for early morning seedlings"}]
	    }
	  ],
	  "observations": []
	}`

	hs, err := history.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	arch, err := hs.RawArchive()
	if err != nil {
		t.Fatal(err)
	}
	if err := arch.Append("2025-05", history.RawEntry{
		Key: "ak-replay-1", Chat: "dm-replay", Day: "2025-05-10",
		At: "2026-12-01T00:00:00Z", Step: "daily", Text: rawAns,
	}); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	// Pre-populate: 1 live entry (will merge), 1 deleted entry (will skip), 1 user-edited entry (will skip).
	mergeText := "The north orchard gate uses keypad code schedule updates every spring season."
	mergeID := curate.EntryID(entry.World, entry.Action, mergeText, "")
	st.S.Entries[mergeID] = &entry.Entry{
		ID: mergeID, Facet: entry.World, Grain: entry.Action, Kind: entry.KindState,
		Text: mergeText, Status: entry.Stable, Origin: entry.Behavior,
		Count: 3, First: "2026-01-01", Last: "2026-06-15",
		Evidence: []entry.Evidence{{Source: entry.SrcChat, Ref: "chats/dm-live", Day: "2026-06-15", N: 1, Who: entry.WhoSelf, Role: "user"}},
	}
	delText := "The old storage shed roof warranty expired on 2025-05-10."
	delID := curate.EntryID(entry.World, entry.Action, delText, "")
	st.S.Entries[delID] = &entry.Entry{
		ID: delID, Facet: entry.World, Grain: entry.Action, Text: delText,
		Status: entry.Candidate, Deleted: true, First: "2025-05-10", Last: "2025-05-10",
	}
	editText := "The potting bench lamp uses warm LED bulbs for early morning seedlings."
	editID := curate.EntryID(entry.World, entry.Action, editText, "")
	st.S.Entries[editID] = &entry.Entry{
		ID: editID, Facet: entry.World, Grain: entry.Action, Text: editText,
		Status: entry.Stable, Count: 1, First: "2026-02-01", Last: "2026-02-01",
		User:     &entry.UserEdit{Text: "User customized lamp note"},
		Evidence: []entry.Evidence{{Source: entry.SrcChat, Ref: "chats/dm-live", Day: "2026-02-01", N: 1, Who: entry.WhoSelf, Role: "user"}},
	}
	if err := st.Save(); err != nil {
		t.Fatal(err)
	}
	stateBefore, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}

	// 1. Default dry-run: exact add/merge/skip counts, zero writes.
	dryRep, err := runHistoryReplayOpts(historyReplayCLIOptions{
		StateDir: dir, KBDir: kbDir, Month: "2025-05", Language: "en", Apply: false,
	})
	if err != nil {
		t.Fatalf("dry-run replay: %v", err)
	}
	if !dryRep.DryRun || dryRep.Applied || dryRep.UndoFile != "" {
		t.Fatalf("dry-run flags wrong: %+v", dryRep)
	}
	if dryRep.WillAdd != 1 || dryRep.WillMerge != 1 || dryRep.WillSkip != 2 {
		t.Fatalf("dry-run counts = add:%d merge:%d skip:%d, want 1/1/2", dryRep.WillAdd, dryRep.WillMerge, dryRep.WillSkip)
	}
	stateAfterDry, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(stateAfterDry) != string(stateBefore) {
		t.Fatal("dry-run replay modified state.json")
	}

	// 2. Apply: writes verified entries and creates pre-write undo mapping.
	undoPath := filepath.Join(dir, "replay-undo.json")
	applyRep, err := runHistoryReplayOpts(historyReplayCLIOptions{
		StateDir: dir, KBDir: kbDir, Month: "2025-05", Language: "en", Apply: true, UndoOut: undoPath,
	})
	if err != nil {
		t.Fatalf("apply replay: %v", err)
	}
	if applyRep.DryRun || !applyRep.Applied || applyRep.Added != 1 || applyRep.Merged != 1 || applyRep.Skipped != 2 {
		t.Fatalf("apply counts wrong: %+v", applyRep)
	}
	if applyRep.UndoFile != undoPath {
		t.Fatalf("undo file = %q, want %q", applyRep.UndoFile, undoPath)
	}

	stAfterApply, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	addID := curate.EntryID(entry.World, entry.Action, "We switched the greenhouse heater fuel delivery to Harbor Supply on 2025-05-10.", "")
	added := stAfterApply.S.Entries[addID]
	if added == nil || added.Status != entry.Candidate || added.Count != 0 || len(added.Evidence) != 1 || added.Evidence[0].Era != entry.EraHistory {
		t.Fatalf("added history fact wrong: %+v", added)
	}
	merged := stAfterApply.S.Entries[mergeID]
	if merged == nil || merged.Count != 3 || merged.Last != "2026-06-15" || merged.First != "2025-05-10" || len(merged.Evidence) != 2 {
		t.Fatalf("merged live entry corrupted: %+v", merged)
	}
	if !stAfterApply.S.Entries[delID].Deleted {
		t.Fatal("deleted entry was resurrected by replay")
	}
	if len(stAfterApply.S.Entries[editID].Evidence) != 1 || stAfterApply.S.Entries[editID].User.Text != "User customized lamp note" {
		t.Fatal("user-edited entry was mutated by replay")
	}

	// 3. Repeat -apply is idempotent (no duplicate entries or evidence rows).
	applyRep2, err := runHistoryReplayOpts(historyReplayCLIOptions{
		StateDir: dir, KBDir: kbDir, Month: "2025-05", Language: "en", Apply: true, UndoOut: filepath.Join(dir, "replay-undo-2.json"),
	})
	if err != nil {
		t.Fatalf("second apply replay: %v", err)
	}
	if applyRep2.Added != 0 {
		t.Fatalf("second apply must add 0 new entries, got %d", applyRep2.Added)
	}
	stAfterApply2, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(stAfterApply2.S.Entries) != len(stAfterApply.S.Entries) ||
		len(stAfterApply2.S.Entries[addID].Evidence) != 1 ||
		len(stAfterApply2.S.Entries[mergeID].Evidence) != 2 ||
		stAfterApply2.S.Entries[mergeID].Count != 3 {
		t.Fatalf("repeat replay was not idempotent: addEv=%d mergeEv=%d count=%d",
			len(stAfterApply2.S.Entries[addID].Evidence), len(stAfterApply2.S.Entries[mergeID].Evidence), stAfterApply2.S.Entries[mergeID].Count)
	}

	// 4. One-step -undo restores exact pre-replay state.
	undoRep, err := runHistoryReplayUndo(dir, undoPath)
	if err != nil {
		t.Fatalf("undo replay: %v", err)
	}
	if !undoRep.Undone || undoRep.RemovedAdded != 1 || undoRep.Restored != 1 {
		t.Fatalf("undo report wrong: %+v", undoRep)
	}
	stUndone, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := stUndone.S.Entries[addID]; exists {
		t.Fatal("undo did not remove newly added entry")
	}
	restoredMerge := stUndone.S.Entries[mergeID]
	if restoredMerge == nil || len(restoredMerge.Evidence) != 1 || restoredMerge.First != "2026-01-01" || restoredMerge.Last != "2026-06-15" || restoredMerge.Count != 3 {
		t.Fatalf("undo did not restore merged entry verbatim: %+v", restoredMerge)
	}
}

// TestHistoryCleanQueueAndResetWatermarkRepeatable verifies both repeatable ops
// commands under dry-run default and -apply.
func TestHistoryCleanQueueAndResetWatermarkRepeatable(t *testing.T) {
	dir := t.TempDir()
	kbDir := filepath.Join(dir, "kb")
	if err := os.MkdirAll(kbDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(kbDir, "owner.json"), []byte(`{"name":"Alex Rivera"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	writeChat := func(id, kind, day, content string) {
		cdir := filepath.Join(kbDir, "chats", id, "messages")
		if err := os.MkdirAll(cdir, 0o700); err != nil {
			t.Fatal(err)
		}
		meta := `{"source":"openwechat","kind":"` + kind + `","name":"Chat ` + id + `","messages":1,"last_at":"` + day + `T10:00:00Z"}`
		if err := os.WriteFile(filepath.Join(kbDir, "chats", id, "meta.json"), []byte(meta), 0o600); err != nil {
			t.Fatal(err)
		}
		if content != "" {
			if err := os.WriteFile(filepath.Join(cdir, day+".md"), []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	longOwner := "- 09:00 Alex Rivera: Detailed greenhouse bench maintenance note covering irrigation pressure, louver alignment, thermal sensors, and morning seedling checks across all beds.\n"
	longStranger := "- 09:05 Jordan Lee: Weekly neighborhood announcement listing community recycling schedules, library hours, and park maintenance dates.\n"

	writeChat("bot-1", "bot", "2025-04-01", longOwner)
	writeChat("grp-0", "group", "2025-04-02", longStranger)
	writeChat("dm-short", "dm", "2025-04-03", "- 09:00 Alex Rivera: ok\n")
	writeChat("dm-missing", "dm", "2025-04-04", "") // missing day file
	writeChat("dm-valid", "dm", "2025-04-05", longOwner)

	hs, err := history.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	q := hs.TypedQueue()
	fpCache := history.NewDayFPCache(hs)
	for _, it := range []history.QueueItem{
		{Chat: "bot-1", Day: "2025-04-01", Fingerprint: "fp1", Era: history.EraHistory, Source: "openwechat"},
		{Chat: "grp-0", Day: "2025-04-02", Fingerprint: "fp2", Era: history.EraHistory, Source: "openwechat"},
		{Chat: "dm-short", Day: "2025-04-03", Fingerprint: "fp3", Era: history.EraHistory, Source: "openwechat"},
		{Chat: "dm-missing", Day: "2025-04-04", Fingerprint: "fp4", Era: history.EraHistory, Source: "openwechat"},
		{Chat: "dm-valid", Day: "2025-04-05", Fingerprint: "fp5", Era: history.EraHistory, Source: "openwechat"},
	} {
		if _, err := q.EnqueueIfNew(it); err != nil {
			t.Fatal(err)
		}
	}
	if err := fpCache.Append(history.DayFingerprint{Chat: "dm-missing", Day: "2025-04-04", Lines: 1, Fingerprint: "fp4", ComputedAt: time.Now().UTC().Format(time.RFC3339)}); err != nil {
		t.Fatal(err)
	}

	// 1. Clean queue dry-run.
	cqDry, err := runHistoryCleanQueue(dir, kbDir, "", false)
	if err != nil {
		t.Fatalf("clean-queue dry-run: %v", err)
	}
	if !cqDry.DryRun || cqDry.MatchedMissingDay != 1 || cqDry.MatchedBot != 1 || cqDry.MatchedGroupNoOwn != 1 || cqDry.MatchedShort != 1 || cqDry.Skipped != 0 {
		t.Fatalf("clean-queue dry-run wrong: %+v", cqDry)
	}
	if pc, _ := q.PendingCount(); pc != 5 {
		t.Fatalf("dry-run must keep 5 pending, got %d", pc)
	}

	// 2. Clean queue apply + repeatability.
	cqApply, err := runHistoryCleanQueue(dir, kbDir, "", true)
	if err != nil {
		t.Fatalf("clean-queue apply: %v", err)
	}
	if cqApply.Skipped != 4 || cqApply.DayFPCleared != 1 {
		t.Fatalf("clean-queue apply wrong: %+v", cqApply)
	}
	if pending, _ := q.Pending(); len(pending) != 1 || pending[0].Chat != "dm-valid" {
		t.Fatalf("expected only dm-valid pending, got %+v", pending)
	}
	// Verify dayfp cleared for dm-missing so reappearance can re-enqueue.
	latestFP, ok, err := history.NewDayFPCache(hs).Latest("dm-missing", "2025-04-04")
	if err != nil || !ok || latestFP.Fingerprint != "" {
		t.Fatalf("dm-missing dayfp not cleared: latest=%+v ok=%v err=%v", latestFP, ok, err)
	}
	cqRepeat, err := runHistoryCleanQueue(dir, kbDir, "", true)
	if err != nil {
		t.Fatalf("clean-queue repeat: %v", err)
	}
	if cqRepeat.Skipped != 0 || cqRepeat.PendingScanned != 1 {
		t.Fatalf("repeat clean-queue must be no-op: %+v", cqRepeat)
	}

	// 3. Watermark reset dry-run, apply, and repeat.
	if err := hs.Watermarks().Save(map[string]history.ChatWatermark{
		"chat-wx-1": {Messages: 10, Source: "openwechat", Scanned: true},
		"chat-wx-2": {Messages: 20, Source: "openwechat", Scanned: true},
		"chat-lk-1": {Messages: 30, Source: "lark", Scanned: true},
	}); err != nil {
		t.Fatal(err)
	}
	wmDry, err := runHistoryResetWatermark(dir, "openwechat", nil, false, false)
	if err != nil {
		t.Fatalf("reset-watermark dry-run: %v", err)
	}
	if !wmDry.DryRun || wmDry.TotalChats != 3 || wmDry.MatchedChats != 2 || wmDry.Reset != 0 {
		t.Fatalf("reset-watermark dry-run wrong: %+v", wmDry)
	}
	wmApply, err := runHistoryResetWatermark(dir, "openwechat", nil, false, true)
	if err != nil {
		t.Fatalf("reset-watermark apply: %v", err)
	}
	if wmApply.Reset != 2 || wmApply.RemainingChats != 1 {
		t.Fatalf("reset-watermark apply wrong: %+v", wmApply)
	}
	wms, err := hs.Watermarks().Load()
	if err != nil || len(wms) != 1 || wms["chat-lk-1"].Source != "lark" {
		t.Fatalf("remaining watermarks wrong: %+v err=%v", wms, err)
	}
	wmRepeat, err := runHistoryResetWatermark(dir, "openwechat", nil, false, true)
	if err != nil {
		t.Fatalf("reset-watermark repeat: %v", err)
	}
	if wmRepeat.MatchedChats != 0 || wmRepeat.Reset != 0 {
		t.Fatalf("repeat reset-watermark must be no-op: %+v", wmRepeat)
	}
}

// TestHistoryAuditMisattributedDryRunWithdrawAndUndo verifies Override 3:
// read-only dry-run listing by default with original (Day, N) coordinates,
// reversible withdrawal via -apply, and one-step restoration via -undo.
func TestHistoryAuditMisattributedDryRunWithdrawAndUndo(t *testing.T) {
	dir := t.TempDir()
	kbDir := filepath.Join(dir, "kb")
	chatDir := filepath.Join(kbDir, "chats", "grp-club", "messages")
	if err := os.MkdirAll(chatDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(kbDir, "owner.json"), []byte(`{"name":"Alex Rivera"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(kbDir, "chats", "grp-club", "meta.json"),
		[]byte(`{"source":"openwechat","kind":"group","name":"Cycling Club","messages":2,"last_at":"2025-05-01T10:00:00Z"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(chatDir, "2025-05-01.md"),
		[]byte("- 09:00 Jordan Lee: I prefer riding steel folding bikes in the rain.\n- 09:05 Alex Rivera: I ride the north river loop on Sunday mornings.\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	st.S.Entries["u-bad-only"] = &entry.Entry{
		ID: "u-bad-only", Facet: entry.Persona, Grain: entry.Action, Text: "Prefers steel folding bikes in the rain.",
		Status: entry.Candidate, First: "2025-05-01", Last: "2025-05-01",
		Evidence: []entry.Evidence{{Source: entry.SrcChat, Ref: "chats/grp-club", Day: "2025-05-01", N: 1, Who: entry.WhoSelf, Era: entry.EraHistory}},
	}
	st.S.Entries["u-mixed"] = &entry.Entry{
		ID: "u-mixed", Facet: entry.Persona, Grain: entry.Action, Text: "Mixed entry with one live row and one misattributed history row.",
		Status: entry.Stable, Count: 1, First: "2025-05-01", Last: "2026-06-01",
		Evidence: []entry.Evidence{
			{Source: entry.SrcChat, Ref: "chats/grp-club", Day: "2025-05-01", N: 1, Who: entry.WhoSelf, Era: entry.EraHistory},
			{Source: entry.SrcChat, Ref: "chats/dm-live", Day: "2026-06-01", N: 1, Who: entry.WhoSelf},
		},
	}
	st.S.Entries["u-owner-ok"] = &entry.Entry{
		ID: "u-owner-ok", Facet: entry.Persona, Grain: entry.Action, Text: "Rides the north river loop on Sunday mornings.",
		Status: entry.Candidate, First: "2025-05-01", Last: "2025-05-01",
		Evidence: []entry.Evidence{{Source: entry.SrcChat, Ref: "chats/grp-club", Day: "2025-05-01", N: 2, Who: entry.WhoSelf, Era: entry.EraHistory}},
	}
	st.S.Entries["w-world-ok"] = &entry.Entry{
		ID: "w-world-ok", Facet: entry.World, Grain: entry.Action, Text: "Club meets at the north river bridge.",
		Status: entry.Candidate, First: "2025-05-01", Last: "2025-05-01",
		Evidence: []entry.Evidence{{Source: entry.SrcChat, Ref: "chats/grp-club", Day: "2025-05-01", N: 1, Who: "person:jordan", Era: entry.EraHistory}},
	}
	if err := st.Save(); err != nil {
		t.Fatal(err)
	}
	stateBefore, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}

	// 1. Default dry-run listing: flags u-bad-only (withdraw) and u-mixed (trim), leaves state untouched.
	dry, err := runHistoryAuditMisattributed(dir, kbDir, "", false, "")
	if err != nil {
		t.Fatalf("audit dry-run: %v", err)
	}
	if !dry.DryRun || dry.FlaggedEntries != 2 || dry.FlaggedEvidence != 2 || len(dry.Items) != 2 {
		t.Fatalf("audit dry-run wrong: %+v", dry)
	}
	wantCoord := []misattributedCoord{{Day: "2025-05-01", N: 1}}
	if dry.Items[0].EntryID != "u-bad-only" || dry.Items[0].Action != "withdraw_entry" || !reflect.DeepEqual(dry.Items[0].FlaggedCoords, wantCoord) {
		t.Fatalf("item[0] wrong: %+v", dry.Items[0])
	}
	if dry.Items[1].EntryID != "u-mixed" || dry.Items[1].Action != "trim_evidence" || !reflect.DeepEqual(dry.Items[1].FlaggedCoords, wantCoord) {
		t.Fatalf("item[1] wrong: %+v", dry.Items[1])
	}
	stateAfterDry, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(stateAfterDry) != string(stateBefore) {
		t.Fatal("dry-run audit modified state.json")
	}

	// 2. Apply withdrawal with undo manifest.
	undoPath := filepath.Join(dir, "misattributed-undo.json")
	applied, err := runHistoryAuditMisattributed(dir, kbDir, "", true, undoPath)
	if err != nil {
		t.Fatalf("audit apply: %v", err)
	}
	if applied.WithdrawnEntries != 1 || applied.TrimmedEntries != 1 || applied.UndoFile != undoPath {
		t.Fatalf("audit apply wrong: %+v", applied)
	}
	stAfter, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := stAfter.S.Entries["u-bad-only"]; exists {
		t.Fatal("u-bad-only was not withdrawn")
	}
	if len(stAfter.S.Entries["u-mixed"].Evidence) != 1 || stAfter.S.Entries["u-mixed"].Evidence[0].Day != "2026-06-01" {
		t.Fatalf("u-mixed live evidence not preserved: %+v", stAfter.S.Entries["u-mixed"].Evidence)
	}
	if stAfter.S.Entries["u-owner-ok"] == nil || stAfter.S.Entries["w-world-ok"] == nil {
		t.Fatal("owner or world entry was erroneously withdrawn")
	}

	// 3. One-step undo restores withdrawn and trimmed entries verbatim.
	undone, err := runHistoryAuditMisattributedUndo(dir, undoPath)
	if err != nil {
		t.Fatalf("audit undo: %v", err)
	}
	if !undone.Undone || undone.RestoredEntries != 2 {
		t.Fatalf("audit undo wrong: %+v", undone)
	}
	stRestored, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if stRestored.S.Entries["u-bad-only"] == nil || len(stRestored.S.Entries["u-mixed"].Evidence) != 2 {
		t.Fatalf("audit undo did not restore entries: bad=%v mixedEv=%d",
			stRestored.S.Entries["u-bad-only"], len(stRestored.S.Entries["u-mixed"].Evidence))
	}
}
