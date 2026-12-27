package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/curate"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/history"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/kbsrc"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/memsrc"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/norm"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/store"
)

type fixedReplyCaller struct {
	reply string
	calls int
}

func (f *fixedReplyCaller) CallContract(_ context.Context, _ history.ContractRequest) (string, error) {
	f.calls++
	return f.reply, nil
}

// TestAppHistoryUnifiedPipelineEndToEnd verifies the full mounted extension flow:
// RunHistoryExecute -> curate.HistoryBridge -> multi-day packing -> facts[] +
// observations[] verification -> Curator.Observe via historyStateSink ->
// original (Day, OrigN) evidence -> historical recall date prefix.
func TestAppHistoryUnifiedPipelineEndToEnd(t *testing.T) {
	kbRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(kbRoot, "owner.json"), []byte(`{"name":"Alex Rivera"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	chatDir := filepath.Join(kbRoot, "chats", "dm-orchard", "messages")
	if err := os.MkdirAll(chatDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(kbRoot, "chats", "dm-orchard", "meta.json"),
		[]byte(`{"source":"openwechat","kind":"dm","name":"Morgan Lin","messages":3,"last_at":"2025-05-02T10:00:00Z"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(chatDir, "2025-05-01.md"),
		[]byte("- 09:00 "+norm.Me+": The orchard drip controller was switched to zone 2 on 2025-05-01 to balance summer watering across the upper and lower hillside terraces.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(chatDir, "2025-05-02.md"),
		[]byte("- 09:00 Morgan Lin: Did you test the valve pressure this morning?\n- 09:10 "+norm.Me+": Yes, I always flush the hillside drip filter before changing pressure valves.\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	fx, err := kbsrc.LoadFixture(kbRoot)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 5, 2, 0, 0, 0, time.UTC)
	cfg := curate.Defaults()
	cfg.HistoryLane.Enabled = true
	cfg.HistoryLane.Mode = curate.HistoryModePilot
	cfg.HistoryLane.PilotMonths = []string{"2025-05"}
	cfg.HistoryLane.HistoryHorizon = "2026-03-01"
	a := newApp()
	a.c = &curate.Curator{Src: fx, St: st, Cfg: cfg, Lang: "en", Loc: time.UTC, Now: func() time.Time { return now }}
	a.openLedger(st.Dir)
	t.Cleanup(a.Close)

	hs, err := history.Open(st.Dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, day := range []string{"2025-05-01", "2025-05-02"} {
		if _, err := hs.TypedQueue().EnqueueIfNew(history.QueueItem{
			Chat: "dm-orchard", Day: day, Fingerprint: "fp-" + day, Era: history.EraHistory, Source: "openwechat", Batch: "e2e",
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Composite lines: line 1 = 2025-05-01 origN 1; line 2 = 2025-05-02 origN 1; line 3 = 2025-05-02 origN 2.
	caller := &fixedReplyCaller{
		reply: `{
		  "summary": [],
		  "facts": [{
		    "kind": "status",
		    "claim": "The orchard drip controller was switched to zone 2 on 2025-05-01.",
		    "about": "orchard drip controller",
		    "when": "2025-05-01",
		    "domain": "life",
		    "confidence": "high",
		    "moment": "kb_lookup",
		    "impact": "Use zone 2 settings when adjusting orchard drip controller schedules.",
		    "impact_object": "orchard drip controller",
		    "evidence": [{"n": 1, "quote": "orchard drip controller was switched to zone 2 on 2025-05-01"}]
		  }],
		  "observations": [{
		    "facet": "persona",
		    "type": "habit",
		    "text": "Always flush the hillside drip filter before changing pressure valves.",
		    "domain": "life",
		    "kind": "trait",
		    "ctx": "real",
		    "confidence": "high",
		    "impact": {"moment": "kb_lookup", "action": "Include hillside drip filter flush step before pressure valve maintenance.", "object": "hillside drip filter"},
		    "evidence": [{"n": 3, "quote": "flush the hillside drip filter before changing pressure valves"}]
		  }]
		}`,
	}
	a.histSeams = &historyRunSeams{
		Caller:       caller,
		Now:          func() time.Time { return now },
		MemorySample: func() int64 { return 16 },
	}

	rep, err := a.RunHistoryExecute(t.Context())
	if err != nil {
		t.Fatalf("RunHistoryExecute: %v", err)
	}
	if rep.BatchesPacked != 1 || rep.ModelCalls != 1 || caller.calls != 1 {
		t.Fatalf("expected 1 packed batch and 1 model call: rep=%+v calls=%d", rep, caller.calls)
	}
	if rep.Processed != 2 || rep.Acked != 2 || rep.FactsProduced != 1 || rep.EntriesProduced != 2 {
		t.Fatalf("unexpected report counts: %+v", rep)
	}

	st.Lock()
	defer st.Unlock()
	if len(st.S.Entries) != 2 {
		t.Fatalf("persisted entries = %d, want 2", len(st.S.Entries))
	}
	var worldE, obsE *entry.Entry
	for _, e := range st.S.Entries {
		if e.Facet == entry.World {
			worldE = e
		} else {
			obsE = e
		}
	}
	if worldE == nil || obsE == nil {
		t.Fatalf("expected 1 World fact and 1 Persona observation, got world=%v obs=%v", worldE, obsE)
	}
	if worldE.Evidence[0].Day != "2025-05-01" || worldE.Evidence[0].N != 1 || worldE.Evidence[0].Era != entry.EraHistory {
		t.Fatalf("world fact evidence wrong: %+v", worldE.Evidence)
	}
	// Composite N=3 must have remapped to original Day=2025-05-02, N=2.
	if obsE.Evidence[0].Day != "2025-05-02" || obsE.Evidence[0].N != 2 || obsE.Evidence[0].Era != entry.EraHistory {
		t.Fatalf("obs evidence leaked composite line number: %+v", obsE.Evidence)
	}
	if worldE.Status != entry.Candidate || worldE.Count != 0 || obsE.Status != entry.Candidate || obsE.Count != 0 {
		t.Fatalf("history entries must stay Candidate/Count=0: world=(%s,%d) obs=(%s,%d)",
			worldE.Status, worldE.Count, obsE.Status, obsE.Count)
	}

	// Verify recallSourceFromEntryWithLookup carries HistoricalDay separately (keeping
	// body text pure for scoring/dedup/truncation) and SelectRecall attaches the
	// historical prefix at render time.
	src := recallSourceFromEntryWithLookup(st.S, worldE, nil, nil)
	if src.HistoricalDay != "2025-05-01" {
		t.Fatalf("all-history world recall source HistoricalDay = %q, want 2025-05-01", src.HistoricalDay)
	}
	if strings.HasPrefix(src.Text, "[Historical record") {
		t.Fatalf("recall source Text must stay pure body text before selection/dedup, got %q", src.Text)
	}
	idx := memsrc.BuildRecallIndex([]memsrc.RecallSource{src}, memsrc.DefaultRecallIndexOptions())
	recRes := memsrc.SelectRecall(memsrc.RecallRequest{
		Trigger:             memsrc.RecallTriggerTurnOpen,
		Domain:              "life",
		IsOwnerPrivateSpace: true,
		Query:               "orchard drip controller zone 2",
		Kinds:               []string{memsrc.RecallKindEntityFact},
	}, idx, nil, now)
	if len(recRes.Items) != 1 || !strings.HasPrefix(recRes.Items[0].Text, "[Historical record 2025-05-01 (past context, not current state)] ") {
		t.Fatalf("rendered recall item missing historical prefix: %+v", recRes.Items)
	}

	// Simulate mid-write crash: state.json already has the committed entries, while
	// extract-done & queue ack were lost before completion -> re-enqueueing and
	// re-running RunHistoryExecute must be completely idempotent (same 2 entries,
	// identical evidence row counts, 0 duplicates).
	evBefore := make(map[string]int, len(st.S.Entries))
	for id, e := range st.S.Entries {
		evBefore[id] = len(e.Evidence)
	}
	st.Unlock()
	if err := os.Remove(filepath.Join(st.Dir, history.DirName, "extract-done.jsonl")); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	hs2, err := history.Open(st.Dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, day := range []string{"2025-05-01", "2025-05-02"} {
		if _, _, err := hs2.TypedQueue().EnqueueSuperseding(history.QueueItem{
			Chat: "dm-orchard", Day: day, Fingerprint: "fp-rerun-" + day, Era: history.EraHistory, Source: "openwechat", Batch: "e2e-rerun",
		}); err != nil {
			t.Fatal(err)
		}
	}
	rep2, err := a.RunHistoryExecute(t.Context())
	if err != nil {
		t.Fatalf("rerun RunHistoryExecute: %v", err)
	}
	if rep2.Processed != 2 || rep2.Acked != 2 {
		t.Fatalf("rerun counts mismatch: %+v", rep2)
	}
	st.Lock()
	if len(st.S.Entries) != 2 {
		t.Fatalf("mid-crash rerun duplicated entries: got %d, want 2", len(st.S.Entries))
	}
	for id, e := range st.S.Entries {
		if len(e.Evidence) != evBefore[id] {
			t.Fatalf("mid-crash rerun altered evidence count on %s: got %d, want %d (%+v)", id, len(e.Evidence), evBefore[id], e.Evidence)
		}
	}
}
