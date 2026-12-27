package main

import (
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/curate"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/history"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/norm"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/store"
)

// snapshotOpsDirHashes captures the exact file tree (relative paths + sizes + SHA-256)
// under root so dry-run tests prove 0 bytes written and 0 files created/modified.
func snapshotOpsDirHashes(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		if d.IsDir() {
			out[rel+"/"] = "dir"
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(b)
		out[rel] = hex.EncodeToString(sum[:])
		return nil
	})
	if err != nil {
		t.Fatalf("snapshotOpsDirHashes(%s): %v", root, err)
	}
	return out
}

func assertDirByteIdentical(t *testing.T, label, root string, before map[string]string) {
	t.Helper()
	after := snapshotOpsDirHashes(t, root)
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("%s modified state directory on dry-run!\nbefore: %v\nafter:  %v", label, before, after)
	}
}

func writeTestKBFile(t *testing.T, kbRoot, rel, body string) {
	t.Helper()
	p := filepath.Join(kbRoot, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestHistoryReplayDryRunApplyAndDeltaUndoPreservesSubsequentEdits covers:
//   - Missing -kb / missing <state>/kb returns an error (never silently replays 0 entries).
//   - Dry-run leaves state directory byte-for-byte identical (0 bytes written).
//   - Dry-run and -apply produce identical add/merge/skip counts (shared computation).
//   - Rapid -apply runs allocate distinct non-colliding undo manifest paths.
//   - Delta -undo strips ONLY the replay's added history coordinates, preserving
//     subsequent user edits and daily observations, and appends compensating events.
func TestHistoryReplayDryRunApplyAndDeltaUndoPreservesSubsequentEdits(t *testing.T) {
	stateDir := t.TempDir()
	kbDir := t.TempDir()

	writeTestKBFile(t, kbDir, "owner.json", `{"name":"Alex Rivera"}`)
	writeTestKBFile(t, kbDir, "chats/dm-ops/meta.json", `{"source":"openwechat","kind":"dm","name":"Morgan Lin","messages":2}`)
	writeTestKBFile(t, kbDir, "chats/dm-ops/messages/2025-05-01.md",
		"- 09:00 "+norm.Me+": The west cedar bench irrigation valve was switched to morning mode on 2025-05-01.\n"+
			"- 09:05 "+norm.Me+": Always label seed trays before moving them to the cold frame.\n")

	existingText := "Always label seed trays before moving them to the cold frame."
	existingID := curate.EntryID(entry.Workflow, entry.Action, existingText, "")

	st, err := store.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	liveEv := entry.Evidence{
		Source: entry.SrcChat, Ref: "chats/dm-live", Day: "2026-11-10", N: 3,
		Who: entry.WhoSelf, Role: "user", Quote: existingText,
	}
	st.Lock()
	existing := &entry.Entry{
		ID: existingID, Facet: entry.Workflow, Grain: entry.Action,
		Text: existingText, Status: entry.Stable, Origin: entry.Behavior,
		Count: 1, First: "2026-11-10", Last: "2026-11-10",
		Evidence: []entry.Evidence{liveEv},
	}
	existing.Claims = entry.NewClaims()
	existing.Claims.SetSeen(existing.Evidence)
	st.PutNewEntry(existing)
	if err := st.Save(); err != nil {
		st.Unlock()
		t.Fatal(err)
	}
	st.Unlock()

	hs, err := history.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	arch, err := hs.RawArchive()
	if err != nil {
		t.Fatal(err)
	}
	replayAns := `{
	  "summary": [],
	  "facts": [{
	    "kind": "status",
	    "claim": "The west cedar bench irrigation valve was switched to morning mode on 2025-05-01.",
	    "about": "west cedar bench",
	    "when": "2025-05-01",
	    "domain": "life",
	    "confidence": "high",
	    "moment": "kb_lookup",
	    "impact": "Check west cedar bench irrigation valve during morning rounds.",
	    "impact_object": "west cedar bench",
	    "evidence": [{"n": 1, "quote": "west cedar bench irrigation valve was switched to morning mode on 2025-05-01"}]
	  }],
	  "observations": [{
	    "facet": "workflow",
	    "type": "rule",
	    "text": "Always label seed trays before moving them to the cold frame.",
	    "domain": "life",
	    "kind": "rule",
	    "ctx": "real",
	    "confidence": "high",
	    "impact": {"moment": "kb_lookup", "action": "Label seed trays before cold frame transfer.", "object": "seed trays"},
	    "evidence": [{"n": 2, "quote": "Always label seed trays before moving them to the cold frame"}]
	  }]
	}`
	if err := arch.Append("2025-05", history.RawEntry{
		Key:          history.ArchiveKeyFor("dm-ops", "2025-05-01", "fp-ops"),
		Chat:         "dm-ops",
		Day:          "2025-05-01",
		At:           "2026-12-01T00:00:00Z",
		Step:         "daily",
		Prompt:       "daily/21",
		InputVersion: history.HistoryInputVersion,
		Text:         replayAns,
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Omitting -kb when <state>/kb does not exist must return an error.
	if _, err := runHistoryReplayOpts(historyReplayCLIOptions{StateDir: stateDir, Month: "2025-05"}); err == nil {
		t.Fatal("history-replay without -kb and without <state>/kb must fail")
	}

	// 2. Dry-run leaves stateDir byte-for-byte identical.
	beforeDry := snapshotOpsDirHashes(t, stateDir)
	dryRep, err := runHistoryReplayOpts(historyReplayCLIOptions{
		StateDir: stateDir, KBDir: kbDir, Month: "2025-05", AsOf: "2026-12-15",
	})
	if err != nil {
		t.Fatalf("dry-run replay: %v", err)
	}
	assertDirByteIdentical(t, "history-replay dry-run", stateDir, beforeDry)
	if !dryRep.DryRun || dryRep.WillAdd != 1 || dryRep.WillMerge != 1 || dryRep.WillSkip != 0 {
		t.Fatalf("dry-run plan mismatch: %+v", dryRep)
	}

	// 3. Apply produces exact same add/merge counts and writes fsynced undo manifest.
	applyRep, err := runHistoryReplayOpts(historyReplayCLIOptions{
		StateDir: stateDir, KBDir: kbDir, Month: "2025-05", AsOf: "2026-12-15", Apply: true,
	})
	if err != nil {
		t.Fatalf("apply replay: %v", err)
	}
	if applyRep.Added != dryRep.WillAdd || applyRep.Merged != dryRep.WillMerge || applyRep.UndoFile == "" {
		t.Fatalf("apply vs dry-run drift or missing undo: apply=%+v dry=%+v", applyRep, dryRep)
	}
	if _, err := os.Stat(applyRep.UndoFile); err != nil {
		t.Fatalf("undo manifest missing at %s: %v", applyRep.UndoFile, err)
	}

	// Simulate subsequent user edit AND a new daily observation on the merged entry AFTER replay.
	stAfterApply, err := store.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	var addedID string
	for id := range stAfterApply.S.Entries {
		if id != existingID {
			addedID = id
		}
	}
	if addedID == "" {
		t.Fatal("expected 1 newly added entry after apply")
	}
	stAfterApply.Lock()
	mergedE := stAfterApply.S.Entries[existingID]
	if len(mergedE.Evidence) != 2 {
		stAfterApply.Unlock()
		t.Fatalf("merged entry evidence len = %d, want 2", len(mergedE.Evidence))
	}
	mergedE.User = &entry.UserEdit{Text: "User edited seed tray wording after replay"}
	postReplayDailyEv := entry.Evidence{
		Source: entry.SrcChat, Ref: "chats/dm-live-2", Day: "2026-12-20", N: 7,
		Who: entry.WhoSelf, Role: "user", Quote: "Confirmed seed tray label workflow",
	}
	mergedE.Evidence = append(mergedE.Evidence, postReplayDailyEv)
	mergedE.Last = "2026-12-20"
	if err := stAfterApply.Save(); err != nil {
		stAfterApply.Unlock()
		t.Fatal(err)
	}
	stAfterApply.Unlock()

	// 4. Delta -undo removes the untouched added entry and strips ONLY the replay's
	//    history evidence coordinate from existingID, preserving both User.Text and postReplayDailyEv.
	undoRep, err := runHistoryReplayUndo(stateDir, applyRep.UndoFile)
	if err != nil {
		t.Fatalf("undo replay: %v", err)
	}
	if !undoRep.Undone || undoRep.RemovedAdded != 1 || undoRep.Restored != 1 {
		t.Fatalf("unexpected undo report: %+v", undoRep)
	}

	stFinal, err := store.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if stFinal.S.Entries[addedID] != nil {
		t.Fatalf("untouched added entry %s was not removed by undo", addedID)
	}
	kept := stFinal.S.Entries[existingID]
	if kept == nil {
		t.Fatalf("merged entry %s disappeared after undo", existingID)
	}
	if kept.User == nil || kept.User.Text != "User edited seed tray wording after replay" {
		t.Fatalf("delta undo clobbered subsequent user edit: %+v", kept.User)
	}
	if len(kept.Evidence) != 2 {
		t.Fatalf("delta undo should leave original live + post-replay daily evidence (2 rows), got %d: %+v", len(kept.Evidence), kept.Evidence)
	}
	for _, ev := range kept.Evidence {
		if ev.Era == entry.EraHistory {
			t.Fatalf("delta undo left replay history evidence behind: %+v", ev)
		}
	}
	if kept.First != "2026-11-10" || kept.Last != "2026-12-20" {
		t.Fatalf("delta undo failed to recompute First/Last: first=%s last=%s", kept.First, kept.Last)
	}
	// Verify compensating events were written to events.jsonl.
	evBytes, err := os.ReadFile(filepath.Join(stateDir, "events.jsonl"))
	if err != nil || !strings.Contains(string(evBytes), "history-replay-undo") {
		t.Fatalf("expected compensating history-replay-undo events in events.jsonl, err=%v", err)
	}

	// 5. Two rapid undo manifest writes allocate distinct non-colliding filenames.
	hsCheck, _ := history.Open(stateDir)
	p1, err := writeUndoManifestSynced(hsCheck, "replay-undo", "", map[string]string{"run": "1"})
	if err != nil {
		t.Fatal(err)
	}
	p2, err := writeUndoManifestSynced(hsCheck, "replay-undo", "", map[string]string{"run": "2"})
	if err != nil {
		t.Fatal(err)
	}
	if p1 == p2 {
		t.Fatalf("rapid undo manifests collided on path %q", p1)
	}
}

// TestHistoryReplayColdTierMergeAndDeltaUndo verifies that history-replay -apply
// merges into a cold-tier entry without creating a duplicate, and -undo strips
// ONLY the added history evidence from the cold-tier entry cleanly.
func TestHistoryReplayColdTierMergeAndDeltaUndo(t *testing.T) {
	t.Setenv("ENKEEP_COLD_TIER", "on")
	stateDir := t.TempDir()
	kbDir := t.TempDir()

	writeTestKBFile(t, kbDir, "owner.json", `{"name":"Alex Rivera"}`)
	writeTestKBFile(t, kbDir, "chats/dm-cold/meta.json", `{"source":"openwechat","kind":"dm","name":"Morgan Lin","messages":1}`)
	writeTestKBFile(t, kbDir, "chats/dm-cold/messages/2025-05-03.md",
		"- 09:00 "+norm.Me+": Always check soil moisture before watering cedar beds.\n")

	coldText := "Always check soil moisture before watering cedar beds."
	coldID := curate.EntryID(entry.Workflow, entry.Action, coldText, "")

	st, err := store.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	st.Lock()
	st.S.ActiveDays = []string{"2024-01-01", "2026-12-02"}
	coldE := &entry.Entry{
		ID: coldID, Facet: entry.Workflow, Grain: entry.Action, Text: coldText,
		Status: entry.Dormant, Origin: entry.Behavior, Count: 1,
		First: "2025-08-01", Last: "2025-08-01",
		Evidence: []entry.Evidence{{Source: entry.SrcChat, Ref: "chats/dm-orig", Day: "2025-08-01", N: 1, Who: entry.WhoSelf, Role: "user", Quote: coldText}},
	}
	hotAnchor := &entry.Entry{
		ID:    curate.EntryID(entry.Workflow, entry.Action, "Keep greenhouse door latched at night.", ""),
		Facet: entry.Workflow, Grain: entry.Action, Text: "Keep greenhouse door latched at night.",
		Status: entry.Stable, Origin: entry.Behavior, Count: 2,
		First: "2026-11-28", Last: "2026-12-01",
		Evidence: []entry.Evidence{{Source: entry.SrcChat, Ref: "chats/dm-hot", Day: "2026-12-01", N: 1, Who: entry.WhoSelf, Role: "user"}},
	}
	st.PutNewEntry(coldE)
	st.PutNewEntry(hotAnchor)
	if err := st.Save(); err != nil {
		st.Unlock()
		t.Fatal(err)
	}
	if err := st.Retier("2026-12-02"); err != nil {
		st.Unlock()
		t.Fatal(err)
	}
	if !st.HasColdTier() || st.S.Entries[coldID] != nil {
		st.Unlock()
		t.Fatalf("expected coldID in unloaded cold tier, hasCold=%v inHot=%v", st.HasColdTier(), st.S.Entries[coldID] != nil)
	}
	st.Unlock()

	hs, err := history.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	arch, err := hs.RawArchive()
	if err != nil {
		t.Fatal(err)
	}
	ans := `{
	  "summary": [],
	  "facts": [],
	  "observations": [{
	    "facet": "workflow",
	    "type": "rule",
	    "text": "Always check soil moisture before watering cedar beds.",
	    "domain": "life",
	    "kind": "rule",
	    "ctx": "real",
	    "confidence": "high",
	    "impact": {"moment": "kb_lookup", "action": "Check soil moisture before watering.", "object": "cedar beds"},
	    "evidence": [{"n": 1, "quote": "Always check soil moisture before watering cedar beds"}]
	  }]
	}`
	if err := arch.Append("2025-05", history.RawEntry{
		Key: history.ArchiveKeyFor("dm-cold", "2025-05-03", "fp-c"), Chat: "dm-cold", Day: "2025-05-03",
		At: "2026-12-02T00:00:00Z", Step: "daily", Prompt: "daily/21", Text: ans,
	}); err != nil {
		t.Fatal(err)
	}

	// Dry-run sees cold entry and reports WillMerge=1 (0 bytes written).
	before := snapshotOpsDirHashes(t, stateDir)
	dryRep, err := runHistoryReplayOpts(historyReplayCLIOptions{StateDir: stateDir, KBDir: kbDir, Month: "2025-05", AsOf: "2026-12-15"})
	if err != nil {
		t.Fatalf("cold dry-run: %v", err)
	}
	assertDirByteIdentical(t, "cold history-replay dry-run", stateDir, before)
	if dryRep.WillMerge != 1 || dryRep.WillAdd != 0 {
		t.Fatalf("cold dry-run should merge into cold entry: %+v", dryRep)
	}

	// Apply merges into cold entry.
	applyRep, err := runHistoryReplayOpts(historyReplayCLIOptions{StateDir: stateDir, KBDir: kbDir, Month: "2025-05", AsOf: "2026-12-15", Apply: true})
	if err != nil {
		t.Fatalf("cold apply: %v", err)
	}
	if applyRep.Merged != 1 || applyRep.Added != 0 {
		t.Fatalf("cold apply mismatch: %+v", applyRep)
	}

	// Verify merged evidence is persisted across hot+cold.
	stMid, err := store.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	stMid.Lock()
	_ = stMid.LoadColdReadOnly()
	midE := stMid.S.Entries[coldID]
	stMid.Unlock()
	if midE == nil || len(midE.Evidence) != 2 {
		t.Fatalf("cold entry should have 2 evidence rows after apply, got %+v", midE)
	}

	// Undo strips ONLY the added history evidence on the cold entry.
	undoRep, err := runHistoryReplayUndo(stateDir, applyRep.UndoFile)
	if err != nil {
		t.Fatalf("cold undo: %v", err)
	}
	if undoRep.Restored != 1 {
		t.Fatalf("cold undo Restored = %d, want 1", undoRep.Restored)
	}
	stEnd, err := store.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	stEnd.Lock()
	_ = stEnd.LoadColdReadOnly()
	endE := stEnd.S.Entries[coldID]
	stEnd.Unlock()
	if endE == nil || len(endE.Evidence) != 1 || endE.Evidence[0].Ref != "chats/dm-orig" || endE.First != "2025-08-01" {
		t.Fatalf("cold entry not cleanly restored after undo: %+v", endE)
	}
}

// TestHistoryOpsServeLockAndMutationGuardsM2 verifies:
//   - Exclusive serve.lock contention blocks writable offline commands while a daemon holds LOCK_SH.
//   - M2: checkOfflineMutationGuards refuses -apply / -undo when live-delta.jsonl has pending
//     events OR when ClaimsReread state is non-empty.
func TestHistoryOpsServeLockAndMutationGuardsM2(t *testing.T) {
	stateDir := t.TempDir()
	kbDir := t.TempDir()
	writeTestKBFile(t, kbDir, "owner.json", `{"name":"Alex Rivera"}`)

	st, err := store.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	st.Lock()
	if err := st.Save(); err != nil {
		st.Unlock()
		t.Fatal(err)
	}
	st.Unlock()

	// 1. Holding LOCK_SH (as running serve daemon does) blocks every writable command.
	sharedLock, err := acquireServeSharedLock(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runHistoryReplayOpts(historyReplayCLIOptions{StateDir: stateDir, KBDir: kbDir, Month: "2025-05", Apply: true}); err == nil || !strings.Contains(err.Error(), "service is running") {
		releaseServeLock(sharedLock)
		t.Fatalf("history-replay -apply must fail under serve lock, got %v", err)
	}
	if _, err := runHistoryCleanQueue(stateDir, kbDir, true); err == nil || !strings.Contains(err.Error(), "service is running") {
		releaseServeLock(sharedLock)
		t.Fatalf("history-clean-queue -apply must fail under serve lock, got %v", err)
	}
	if _, err := runHistoryResetWatermark(stateDir, "", nil, true, true); err == nil || !strings.Contains(err.Error(), "service is running") {
		releaseServeLock(sharedLock)
		t.Fatalf("history-reset-watermark -apply must fail under serve lock, got %v", err)
	}
	if _, err := runHistoryAuditMisattributed(stateDir, kbDir, true, ""); err == nil || !strings.Contains(err.Error(), "service is running") {
		releaseServeLock(sharedLock)
		t.Fatalf("history-audit-misattributed -apply must fail under serve lock, got %v", err)
	}
	releaseServeLock(sharedLock)

	// 2. M2a: pending live-delta.jsonl blocks history-replay -apply and history-audit-misattributed -apply.
	ld, _, err := store.OpenLiveDelta(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := ld.AppendBatch([]store.LiveDeltaEvent{{
		Kind: store.LiveDeltaMarkWrong, At: "2026-12-20T00:00:00Z", TargetIDs: []string{"e-pending"},
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := runHistoryReplayOpts(historyReplayCLIOptions{StateDir: stateDir, KBDir: kbDir, Month: "2025-05", Apply: true}); err == nil || !strings.Contains(err.Error(), "live-delta") {
		t.Fatalf("M2: pending live-delta must block history-replay -apply, got %v", err)
	}
	if _, err := runHistoryAuditMisattributed(stateDir, kbDir, true, ""); err == nil || !strings.Contains(err.Error(), "live-delta") {
		t.Fatalf("M2: pending live-delta must block history-audit-misattributed -apply, got %v", err)
	}

	// 3. M2b: non-empty ClaimsReread blocks history-replay -apply and history-audit-misattributed -apply.
	stateDir2 := t.TempDir()
	st2, err := store.Open(stateDir2)
	if err != nil {
		t.Fatal(err)
	}
	st2.Lock()
	st2.S.ClaimsReread = map[string][]string{"entry-1": {"2026-12-01"}}
	if err := st2.Save(); err != nil {
		st2.Unlock()
		t.Fatal(err)
	}
	st2.Unlock()
	if _, err := runHistoryReplayOpts(historyReplayCLIOptions{StateDir: stateDir2, KBDir: kbDir, Month: "2025-05", Apply: true}); err == nil || !strings.Contains(err.Error(), "claims re-read") {
		t.Fatalf("M2: non-empty ClaimsReread must block history-replay -apply, got %v", err)
	}
	if _, err := runHistoryAuditMisattributed(stateDir2, kbDir, true, ""); err == nil || !strings.Contains(err.Error(), "claims re-read") {
		t.Fatalf("M2: non-empty ClaimsReread must block history-audit-misattributed -apply, got %v", err)
	}
}

// TestHistoryCleanQueuePreservesExtractDoneAndMatchesPackedAdmission verifies:
//   - Dry-run writes 0 bytes (directory byte-for-byte identical).
//   - Items with ExtractDone markers (done.Has(key)) are NEVER skipped.
//   - Consecutive short DM days that pack above threshold are preserved.
//   - Missing days (clearing dayfp), bot chats, zero-owner groups (including
//     same-name stranger), and lone short fragments are skipped on -apply.
func TestHistoryCleanQueuePreservesExtractDoneAndMatchesPackedAdmission(t *testing.T) {
	stateDir := t.TempDir()
	kbDir := t.TempDir()
	writeTestKBFile(t, kbDir, "owner.json", `{"name":"Alex Rivera"}`)

	longOwner := "- 09:00 " + norm.Me + ": We finished tuning the greenhouse ventilation louvers and verified the morning watering timer across all four cedar benches before noon.\n"
	longStranger := "- 09:05 Alex Rivera: Posting the automated neighborhood newsletter digest with weekly recycling hours, street sweeping schedules, and park notices.\n"
	shortDM := "- 09:00 " + norm.Me + ": Checked greenhouse south vent sensor reading today.\n"

	writeTestKBFile(t, kbDir, "chats/bot-1/meta.json", `{"source":"openwechat","kind":"bot","name":"Alerts"}`)
	writeTestKBFile(t, kbDir, "chats/bot-1/messages/2025-04-01.md", longOwner)

	writeTestKBFile(t, kbDir, "chats/grp-stranger/meta.json", `{"source":"openwechat","kind":"group","name":"Neighborhood"}`)
	writeTestKBFile(t, kbDir, "chats/grp-stranger/messages/2025-04-01.md", longStranger)

	writeTestKBFile(t, kbDir, "chats/dm-lone/meta.json", `{"source":"openwechat","kind":"dm","name":"Sam"}`)
	writeTestKBFile(t, kbDir, "chats/dm-lone/messages/2025-04-01.md", shortDM)

	// 3 consecutive short DM days (~55B each -> 165B packed >= 120B -> MUST be preserved!).
	writeTestKBFile(t, kbDir, "chats/dm-pack/meta.json", `{"source":"openwechat","kind":"dm","name":"Morgan"}`)
	writeTestKBFile(t, kbDir, "chats/dm-pack/messages/2025-04-01.md", shortDM)
	writeTestKBFile(t, kbDir, "chats/dm-pack/messages/2025-04-02.md", shortDM)
	writeTestKBFile(t, kbDir, "chats/dm-pack/messages/2025-04-03.md", shortDM)

	// Short/missing item that ALREADY has an extract-done marker -> MUST be preserved!
	writeTestKBFile(t, kbDir, "chats/dm-archived/meta.json", `{"source":"openwechat","kind":"dm","name":"Jordan"}`)
	writeTestKBFile(t, kbDir, "chats/dm-archived/messages/2025-04-01.md", "- 09:00 "+norm.Me+": ok\n")

	hs, err := history.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	q := hs.TypedQueue()
	fpCache := history.NewDayFPCache(hs)
	items := []history.QueueItem{
		{Chat: "dm-missing", Day: "2025-04-01", Fingerprint: "fp-miss", Era: history.EraHistory, Source: "openwechat"},
		{Chat: "bot-1", Day: "2025-04-01", Fingerprint: "fp-bot", Era: history.EraHistory, Source: "openwechat"},
		{Chat: "grp-stranger", Day: "2025-04-01", Fingerprint: "fp-grp", Era: history.EraHistory, Source: "openwechat"},
		{Chat: "dm-lone", Day: "2025-04-01", Fingerprint: "fp-lone", Era: history.EraHistory, Source: "openwechat"},
		{Chat: "dm-pack", Day: "2025-04-01", Fingerprint: "fp-p1", Era: history.EraHistory, Source: "openwechat"},
		{Chat: "dm-pack", Day: "2025-04-02", Fingerprint: "fp-p2", Era: history.EraHistory, Source: "openwechat"},
		{Chat: "dm-pack", Day: "2025-04-03", Fingerprint: "fp-p3", Era: history.EraHistory, Source: "openwechat"},
		{Chat: "dm-archived", Day: "2025-04-01", Fingerprint: "fp-arch", Era: history.EraHistory, Source: "openwechat"},
	}
	for _, it := range items {
		if _, err := q.EnqueueIfNew(it); err != nil {
			t.Fatal(err)
		}
	}
	if err := fpCache.Append(history.DayFingerprint{
		Chat: "dm-missing", Day: "2025-04-01", Fingerprint: "fp-miss",
		ComputedAt: time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}
	if err := hs.ExtractDone().Append(history.ExtractDoneRecord{
		Key:  history.QueueKey("dm-archived", "2025-04-01", "fp-arch"),
		Chat: "dm-archived", Day: "2025-04-01", Fingerprint: "fp-arch",
		Mode: "shadow", Month: "2025-04", ArchiveKey: "h3/dm-archived/2025-04-01#fp-arch",
	}); err != nil {
		t.Fatal(err)
	}

	// Dry-run leaves stateDir byte-for-byte identical.
	before := snapshotOpsDirHashes(t, stateDir)
	dryRep, err := runHistoryCleanQueue(stateDir, kbDir, false)
	if err != nil {
		t.Fatalf("clean-queue dry-run: %v", err)
	}
	assertDirByteIdentical(t, "history-clean-queue dry-run", stateDir, before)
	if dryRep.PreservedHasDone != 1 || dryRep.MatchedMissingDay != 1 || dryRep.MatchedBot != 1 || dryRep.MatchedGroupNoOwn != 1 || dryRep.MatchedShort != 1 {
		t.Fatalf("unexpected clean-queue dry-run counts: %+v", dryRep)
	}

	// Apply skips only the 4 excluded items, preserving the 3 packed DM days + 1 archived item.
	appRep, err := runHistoryCleanQueue(stateDir, kbDir, true)
	if err != nil {
		t.Fatalf("clean-queue apply: %v", err)
	}
	if appRep.Skipped != 4 || appRep.DayFPCleared != 1 || appRep.PreservedHasDone != 1 {
		t.Fatalf("unexpected clean-queue apply counts: %+v", appRep)
	}
	pending, err := hs.TypedQueue().Pending()
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 4 {
		t.Fatalf("remaining pending = %d, want 4 (3 packed DM + 1 done-backed): %+v", len(pending), pending)
	}
}

// TestHistoryResetWatermarkDryRunAndApply verifies dry-run byte-for-byte safety
// and selective watermark resets.
func TestHistoryResetWatermarkDryRunAndApply(t *testing.T) {
	stateDir := t.TempDir()
	hs, err := history.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := hs.Watermarks().Save(map[string]history.ChatWatermark{
		"c-1": {Source: "openwechat", LastAt: "2025-05-01T00:00:00Z"},
		"c-2": {Source: "lark", LastAt: "2025-05-02T00:00:00Z"},
		"c-3": {Source: "openwechat", LastAt: "2025-05-03T00:00:00Z"},
	}); err != nil {
		t.Fatal(err)
	}

	before := snapshotOpsDirHashes(t, stateDir)
	dryRep, err := runHistoryResetWatermark(stateDir, "openwechat", nil, false, false)
	if err != nil {
		t.Fatalf("reset-watermark dry-run: %v", err)
	}
	assertDirByteIdentical(t, "history-reset-watermark dry-run", stateDir, before)
	if dryRep.MatchedChats != 2 || dryRep.RemainingChats != 1 {
		t.Fatalf("unexpected dry-run report: %+v", dryRep)
	}

	appRep, err := runHistoryResetWatermark(stateDir, "openwechat", nil, false, true)
	if err != nil {
		t.Fatalf("reset-watermark apply: %v", err)
	}
	if appRep.Reset != 2 || appRep.RemainingChats != 1 {
		t.Fatalf("unexpected apply report: %+v", appRep)
	}
	wms, err := hs.Watermarks().Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(wms) != 1 || wms["c-2"].Source != "lark" {
		t.Fatalf("unexpected remaining watermarks: %+v", wms)
	}
}

// TestHistoryAuditMisattributedHotAndColdTierWithClaimsAndUndo verifies:
//   - Dry-run leaves stateDir byte-for-byte identical.
//   - Scans BOTH hot and cold tiers.
//   - Flags same-name stranger ("Alex Rivera") and ordinary stranger lines in groups
//     as misattributed, while preserving genuine norm.Me ("我") lines.
//   - Reuses StripEntryEvidenceCoords to update Evidence, Claims, First, Last, Kinds,
//     and append compensating events to events.jsonl.
//   - Delta -undo restores withdrawn entries and stripped rows without clobbering
//     subsequent user edits.
func TestHistoryAuditMisattributedHotAndColdTierWithClaimsAndUndo(t *testing.T) {
	t.Setenv("ENKEEP_COLD_TIER", "on")
	stateDir := t.TempDir()
	kbDir := t.TempDir()

	writeTestKBFile(t, kbDir, "owner.json", `{"name":"Alex Rivera"}`)
	writeTestKBFile(t, kbDir, "chats/grp-club/meta.json", `{"source":"openwechat","kind":"group","name":"Garden Club"}`)
	writeTestKBFile(t, kbDir, "chats/grp-club/messages/2025-04-01.md",
		"- 09:00 Alex Rivera: Always prune roses in February.\n"+
			"- 09:05 Jordan Lee: Prefers terracotta pots for herbs.\n"+
			"- 09:10 "+norm.Me+": Always soak cedar stakes overnight.\n")

	// 1. Hot mixed entry: 1 misattributed same-name stranger history row + 1 genuine live row.
	mixedID := curate.EntryID(entry.Workflow, entry.Action, "Always prune roses in February.", "")
	mixedE := &entry.Entry{
		ID: mixedID, Facet: entry.Workflow, Grain: entry.Action, Text: "Always prune roses in February.",
		Status: entry.Stable, Origin: entry.Behavior, Count: 1,
		First: "2025-04-01", Last: "2026-11-20",
		Evidence: []entry.Evidence{
			{Source: entry.SrcChat, Ref: "chats/grp-club", Day: "2025-04-01", N: 1, Era: entry.EraHistory, Who: entry.WhoSelf, Role: "user"},
			{Source: entry.SrcChat, Ref: "chats/dm-live", Day: "2026-11-20", N: 1, Who: entry.WhoSelf, Role: "user"},
		},
	}
	mixedE.Claims = entry.NewClaims()
	mixedE.Claims.SetSeen(mixedE.Evidence)

	// 2. Cold pure-misattributed entry (Dormant -> retiers to cold tier!).
	coldBadID := curate.EntryID(entry.Persona, entry.Action, "Prefers terracotta pots for herbs.", "")
	coldBadE := &entry.Entry{
		ID: coldBadID, Facet: entry.Persona, Grain: entry.Action, Text: "Prefers terracotta pots for herbs.",
		Status: entry.Dormant, Origin: entry.Behavior, Count: 0,
		First: "2025-04-01", Last: "2025-04-01",
		Evidence: []entry.Evidence{
			{Source: entry.SrcChat, Ref: "chats/grp-club", Day: "2025-04-01", N: 2, Era: entry.EraHistory, Who: entry.WhoSelf, Role: "user"},
		},
	}

	// 3. Hot genuine owner group entry (norm.Me) -> MUST NOT be flagged.
	goodID := curate.EntryID(entry.Workflow, entry.Action, "Always soak cedar stakes overnight.", "")
	goodE := &entry.Entry{
		ID: goodID, Facet: entry.Workflow, Grain: entry.Action, Text: "Always soak cedar stakes overnight.",
		Status: entry.Stable, Origin: entry.Behavior, Count: 1,
		First: "2025-04-01", Last: "2025-04-01",
		Evidence: []entry.Evidence{
			{Source: entry.SrcChat, Ref: "chats/grp-club", Day: "2025-04-01", N: 3, Era: entry.EraHistory, Who: entry.WhoSelf, Role: "user"},
		},
	}

	st, err := store.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	st.Lock()
	st.S.ActiveDays = []string{"2025-04-01", "2026-12-02"}
	for _, e := range []*entry.Entry{mixedE, coldBadE, goodE} {
		st.PutNewEntry(e)
	}
	if err := st.Save(); err != nil {
		st.Unlock()
		t.Fatal(err)
	}
	if err := st.Retier("2026-12-02"); err != nil {
		st.Unlock()
		t.Fatal(err)
	}
	if !st.HasColdTier() || st.S.Entries[coldBadID] != nil {
		st.Unlock()
		t.Fatalf("expected coldBadID in unloaded cold tier, hasCold=%v inHot=%v", st.HasColdTier(), st.S.Entries[coldBadID] != nil)
	}
	st.Unlock()

	// Dry-run sees BOTH hot mixed and cold bad entries with 0 bytes written.
	before := snapshotOpsDirHashes(t, stateDir)
	dryRep, err := runHistoryAuditMisattributed(stateDir, kbDir, false, "")
	if err != nil {
		t.Fatalf("audit dry-run: %v", err)
	}
	assertDirByteIdentical(t, "history-audit-misattributed dry-run", stateDir, before)
	if dryRep.FlaggedEntries != 2 || dryRep.FlaggedEvidence != 2 {
		t.Fatalf("audit dry-run must flag both hot + cold misattributed entries: %+v", dryRep)
	}

	// Apply strips mixed hot entry & withdraws cold bad entry.
	appRep, err := runHistoryAuditMisattributed(stateDir, kbDir, true, "")
	if err != nil {
		t.Fatalf("audit apply: %v", err)
	}
	if appRep.WithdrawnEntries != 1 || appRep.TrimmedEntries != 1 || appRep.UndoFile == "" {
		t.Fatalf("unexpected audit apply report: %+v", appRep)
	}

	stMid, err := store.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	stMid.Lock()
	_ = stMid.LoadColdReadOnly()
	if stMid.S.Entries[coldBadID] != nil {
		stMid.Unlock()
		t.Fatal("cold misattributed entry should have been withdrawn")
	}
	if stMid.S.Entries[goodID] == nil || len(stMid.S.Entries[goodID].Evidence) != 1 {
		stMid.Unlock()
		t.Fatalf("genuine norm.Me entry was harmed: %+v", stMid.S.Entries[goodID])
	}
	mMid := stMid.S.Entries[mixedID]
	if mMid == nil || len(mMid.Evidence) != 1 || mMid.First != "2026-11-20" || mMid.Last != "2026-11-20" {
		stMid.Unlock()
		t.Fatalf("mixed entry not cleanly stripped/recomputed: %+v", mMid)
	}
	// User edits the trimmed entry BEFORE running -undo: undo must preserve this edit!
	stMid.Unlock()

	stEdit, err := store.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	stEdit.Lock()
	stEdit.S.Entries[mixedID].User = &entry.UserEdit{Text: "User edited pruning rule"}
	if err := stEdit.Save(); err != nil {
		stEdit.Unlock()
		t.Fatal(err)
	}
	stEdit.Unlock()

	// Undo restores withdrawn cold entry and delta-merges stripped row back while preserving user edit.
	undoRep, err := runHistoryAuditMisattributedUndo(stateDir, appRep.UndoFile)
	if err != nil {
		t.Fatalf("audit undo: %v", err)
	}
	if !undoRep.Undone || undoRep.RestoredEntries != 2 {
		t.Fatalf("unexpected audit undo report: %+v", undoRep)
	}
	stEnd, err := store.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	stEnd.Lock()
	_ = stEnd.LoadColdReadOnly()
	defer stEnd.Unlock()
	if stEnd.S.Entries[coldBadID] == nil {
		t.Fatal("audit undo failed to restore withdrawn cold entry")
	}
	mEnd := stEnd.S.Entries[mixedID]
	if mEnd == nil || len(mEnd.Evidence) != 2 || mEnd.User == nil || mEnd.User.Text != "User edited pruning rule" {
		t.Fatalf("audit undo failed to preserve user edit or restore evidence: %+v", mEnd)
	}
}
