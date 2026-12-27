package store

import (
	"testing"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
)

func TestRewriteColdEntriesRoundTripAndNoOp(t *testing.T) {
	restore := SetColdTierMinEntriesForTest(1)
	defer restore()

	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	st.S.Entries["w-hot"] = &entry.Entry{
		ID: "w-hot", Facet: entry.World, Grain: entry.Action, Status: entry.Stable,
		Domain: entry.Work, Text: "hot work fact", First: "2026-12-20", Last: "2026-12-20",
	}
	st.S.Entries["w-cold-1"] = &entry.Entry{
		ID: "w-cold-1", Facet: entry.World, Grain: entry.Action, Status: entry.Candidate,
		Domain: entry.Work, Text: "cold personal note", First: "2026-06-01", Last: "2026-06-01",
		Evidence: []entry.Evidence{{Source: entry.SrcChat, Ref: "chats/c1", Day: "2026-06-01", Quote: "q1"}},
	}
	st.S.Entries["j-cold-2"] = &entry.Entry{
		ID: "j-cold-2", Facet: entry.Judgement, Grain: entry.Action, Status: entry.Candidate,
		Domain: entry.Work, Categories: []entry.Category{{Name: entry.CatHealth, By: entry.ByModel}},
		Text: "cold engineering rule", First: "2026-06-01", Last: "2026-06-01",
		Evidence: []entry.Evidence{{Source: entry.SrcAgent, Ref: "agents/a1", Day: "2026-06-01", Quote: "q2"}},
	}
	if err := st.Save(); err != nil {
		t.Fatalf("save: %v", err)
	}
	if err := st.Retier("2026-12-26"); err != nil {
		t.Fatalf("retier: %v", err)
	}
	if !st.HasColdTier() || st.Entries().ColdLen() < 2 {
		t.Fatalf("expected cold entries, got hasCold=%v coldLen=%d", st.HasColdTier(), st.Entries().ColdLen())
	}
	gen0 := st.S.ColdGeneration()

	// No-op rewrite does not bump generation.
	n, err := st.RewriteColdEntries(func(e *entry.Entry) bool { return false })
	if err != nil || n != 0 || st.S.ColdGeneration() != gen0 {
		t.Fatalf("no-op rewrite: n=%d err=%v gen=%d want=%d", n, err, st.S.ColdGeneration(), gen0)
	}

	// Mutate both cold entries.
	n, err = st.RewriteColdEntries(func(e *entry.Entry) bool {
		switch e.ID {
		case "w-cold-1":
			e.Domain = entry.Life
			return true
		case "j-cold-2":
			e.Categories = nil
			return true
		}
		return false
	})
	if err != nil || n != 2 {
		t.Fatalf("mutate rewrite: n=%d err=%v", n, err)
	}
	if st.S.ColdGeneration() != gen0+1 {
		t.Fatalf("expected cold generation %d, got %d", gen0+1, st.S.ColdGeneration())
	}

	// Reopen and verify labels and intact evidence via sparse index lookup.
	reopened, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	e1 := reopened.S.ColdEntryByID("w-cold-1")
	if e1 == nil || e1.Domain != entry.Life || len(e1.Evidence) != 1 || e1.Evidence[0].Quote != "q1" {
		t.Fatalf("unexpected w-cold-1 after reopen: %+v", e1)
	}
	e2 := reopened.S.ColdEntryByID("j-cold-2")
	if e2 == nil || e2.Domain != entry.Work || len(e2.Categories) != 0 || len(e2.Evidence) != 1 || e2.Evidence[0].Quote != "q2" {
		t.Fatalf("unexpected j-cold-2 after reopen: %+v", e2)
	}

	// Rollback via RewriteColdEntries restores exact original labels.
	n, err = reopened.RewriteColdEntries(func(e *entry.Entry) bool {
		switch e.ID {
		case "w-cold-1":
			e.Domain = entry.Work
			return true
		case "j-cold-2":
			e.Categories = []entry.Category{{Name: entry.CatHealth, By: entry.ByModel}}
			return true
		}
		return false
	})
	if err != nil || n != 2 {
		t.Fatalf("rollback rewrite: n=%d err=%v", n, err)
	}
	e1 = reopened.S.ColdEntryByID("w-cold-1")
	e2 = reopened.S.ColdEntryByID("j-cold-2")
	if e1 == nil || e1.Domain != entry.Work || e2 == nil || len(e2.Categories) != 1 || e2.Categories[0].Name != entry.CatHealth {
		t.Fatalf("rollback mismatch: e1=%+v e2=%+v", e1, e2)
	}
}
