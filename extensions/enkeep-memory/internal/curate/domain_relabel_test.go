package curate

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/model"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/store"
)

type fakeRelabelModel struct {
	verdicts map[string]relabelDecision
	calls    atomic.Int32
}

func (f *fakeRelabelModel) Complete(_ context.Context, r model.Request) (model.Response, error) {
	f.calls.Add(1)
	var req struct {
		Items []relabelItemPayload `json:"items"`
	}
	if err := json.Unmarshal([]byte(r.User), &req); err != nil {
		return model.Response{}, err
	}
	type resItem struct {
		ID         string   `json:"id"`
		Verdict    string   `json:"verdict"`
		Categories []string `json:"categories"`
		Reason     string   `json:"reason"`
	}
	var res []resItem
	for _, it := range req.Items {
		dec, ok := f.verdicts[it.ID]
		if !ok {
			dec = relabelDecision{Verdict: entry.Work, Reason: "default_work"}
		}
		cats := dec.Categories
		if cats == nil {
			cats = []string{}
		}
		res = append(res, resItem{ID: it.ID, Verdict: dec.Verdict, Categories: cats, Reason: dec.Reason})
	}
	b, _ := json.Marshal(map[string]any{"results": res})
	return model.Response{Text: string(b), Model: "gemini-4-neon"}, nil
}

func TestRelabelStoreDomainsBidirectionalHotColdIdempotentAndRollback(t *testing.T) {
	restore := store.SetColdTierMinEntriesForTest(1)
	defer restore()

	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	// Hot entries:
	// 1) work mislabeled life (interaction facet, verifying expanded facets beyond persona/world/workflow)
	st.S.Entries["i-life"] = &entry.Entry{
		ID: "i-life", Facet: entry.Interaction, Grain: entry.Action, Status: entry.Stable,
		Domain: entry.Work, Text: "personal visa reminder", First: "2026-12-20", Last: "2026-12-20",
	}
	// 2) work dirty health category (direction 2)
	st.S.Entries["j-dirty"] = &entry.Entry{
		ID: "j-dirty", Facet: entry.Judgement, Grain: entry.Action, Status: entry.Stable,
		Domain: entry.Work, Categories: []entry.Category{{Name: entry.CatHealth, By: entry.ByModel}},
		Text: "engineering rule about service health check", First: "2026-12-20", Last: "2026-12-20",
	}
	// 3) uncertain entry (must stay untouched)
	st.S.Entries["w-unc"] = &entry.Entry{
		ID: "w-unc", Facet: entry.World, Grain: entry.Action, Status: entry.Stable,
		Domain: entry.Work, Text: "ambiguous short fragment", First: "2026-12-20", Last: "2026-12-20",
	}
	// Cold entries:
	// 4) cold work mislabeled health
	st.S.Entries["w-cold-health"] = &entry.Entry{
		ID: "w-cold-health", Facet: entry.World, Grain: entry.Action, Status: entry.Candidate,
		Domain: entry.Work, Text: "cold personal sleep heart rate", First: "2026-06-01", Last: "2026-06-01",
	}
	// 5) cold dirty health category tainting a derived rule
	st.S.Entries["j-cold-dirty"] = &entry.Entry{
		ID: "j-cold-dirty", Facet: entry.Judgement, Grain: entry.Action, Status: entry.Candidate,
		Domain: entry.Work, Categories: []entry.Category{{Name: entry.CatHealth, By: entry.ByModel}},
		Text: "cold engineering rule mislabeled health", First: "2026-06-01", Last: "2026-06-01",
	}
	if err := st.Save(); err != nil {
		t.Fatalf("save: %v", err)
	}
	if err := st.Retier("2026-12-26"); err != nil {
		t.Fatalf("retier: %v", err)
	}

	fm := &fakeRelabelModel{verdicts: map[string]relabelDecision{
		"i-life":        {Verdict: entry.Life, Categories: []string{entry.CatLegalID}, Reason: "personal_visa"},
		"j-dirty":       {Verdict: entry.Work, Reason: "eng_rule"},
		"w-unc":         {Verdict: "uncertain", Reason: "too_ambiguous"},
		"w-cold-health": {Verdict: entry.Health, Categories: []string{entry.CatHealth}, Reason: "personal_sleep"},
		"j-cold-dirty":  {Verdict: entry.Work, Reason: "eng_rule"},
	}}
	mapPath := filepath.Join(dir, "mapping.json")
	cachePath := filepath.Join(dir, "cache.jsonl")

	opts := DomainRelabelOptions{
		IncludeCold:  true,
		Direction:    "both",
		BatchSize:    10,
		Concurrency:  2,
		RPM:          10,
		MarkComplete: true,
		MappingPath:  mapPath,
		CachePath:    cachePath,
		Model:        fm,
	}

	// Dry-run leaves state untouched while writing mapping and populating cache.
	dryOpts := opts
	dryOpts.DryRun = true
	dryRep, _, err := RelabelStoreDomains(context.Background(), st, dryOpts)
	if err != nil {
		t.Fatalf("dry-run: %v", err)
	}
	if dryRep.Applied || dryRep.TotalChanges != 4 || dryRep.UncertainCount != 1 {
		t.Fatalf("unexpected dryRep: %+v", dryRep)
	}
	if st.S.Entries["i-life"].Domain != entry.Work || st.S.DomainRelabelVersion != 0 {
		t.Fatalf("dry-run mutated state")
	}

	// Apply reuses cache (zero extra model calls) and updates both hot and cold tiers.
	callsAfterDry := fm.calls.Load()
	applyRep, _, err := RelabelStoreDomains(context.Background(), st, opts)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if !applyRep.Applied || applyRep.HotChanges != 2 || applyRep.ColdChanges != 2 || applyRep.UncertainCount != 1 {
		t.Fatalf("unexpected applyRep: %+v", applyRep)
	}
	if fm.calls.Load() != callsAfterDry || applyRep.ModelCacheHits != 5 {
		t.Fatalf("expected full cache reuse: calls=%d/%d hits=%d", fm.calls.Load(), callsAfterDry, applyRep.ModelCacheHits)
	}
	if st.S.Entries["i-life"].Domain != entry.Life || !slices.Contains(st.S.Entries["i-life"].Cats(), entry.CatLegalID) {
		t.Fatalf("i-life not relabeled: %+v", st.S.Entries["i-life"])
	}
	if st.S.Entries["j-dirty"].Domain != entry.Work || len(st.S.Entries["j-dirty"].Categories) != 0 {
		t.Fatalf("j-dirty not cleaned: %+v", st.S.Entries["j-dirty"])
	}
	if st.S.Entries["w-unc"].Domain != entry.Work {
		t.Fatalf("uncertain entry should stay unchanged: %+v", st.S.Entries["w-unc"])
	}
	coldH := st.S.ColdEntryByID("w-cold-health")
	if coldH == nil || coldH.Domain != entry.Health || !slices.Contains(coldH.Cats(), entry.CatHealth) {
		t.Fatalf("cold health not relabeled: %+v", coldH)
	}
	coldD := st.S.ColdEntryByID("j-cold-dirty")
	if coldD == nil || coldD.Domain != entry.Work || len(coldD.Categories) != 0 {
		t.Fatalf("cold dirty not cleaned: %+v", coldD)
	}

	// Idempotent repeat run produces 0 changes (do not overwrite the rollback mapping).
	repeatOpts := opts
	repeatOpts.MappingPath = ""
	repeatRep, _, err := RelabelStoreDomains(context.Background(), st, repeatOpts)
	if err != nil {
		t.Fatalf("repeat: %v", err)
	}
	if repeatRep.TotalChanges != 0 || repeatRep.Applied {
		t.Fatalf("expected idempotent 0 changes, got %+v", repeatRep)
	}

	// One-step rollback restores exact pre-relabel labels on both hot and cold tiers.
	mapping, err := ReadDomainRelabelMapping(mapPath)
	if err != nil {
		t.Fatalf("read mapping: %v", err)
	}
	hr, cr, changed, err := RollbackStoreDomainRelabel(st, mapping)
	if err != nil || !changed || hr != 2 || cr != 2 {
		t.Fatalf("rollback: hr=%d cr=%d changed=%v err=%v", hr, cr, changed, err)
	}
	reopened, err := store.Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if reopened.S.DomainRelabelVersion != 0 {
		t.Fatalf("relabel_version not restored: %d", reopened.S.DomainRelabelVersion)
	}
	if reopened.S.Entries["i-life"].Domain != entry.Work || len(reopened.S.Entries["i-life"].Categories) != 0 {
		t.Fatalf("i-life not restored: %+v", reopened.S.Entries["i-life"])
	}
	if len(reopened.S.Entries["j-dirty"].Categories) != 1 || reopened.S.Entries["j-dirty"].Categories[0].Name != entry.CatHealth {
		t.Fatalf("j-dirty not restored: %+v", reopened.S.Entries["j-dirty"])
	}
	if e := reopened.S.ColdEntryByID("w-cold-health"); e == nil || e.Domain != entry.Work || len(e.Categories) != 0 {
		t.Fatalf("w-cold-health not restored: %+v", e)
	}
	if e := reopened.S.ColdEntryByID("j-cold-dirty"); e == nil || len(e.Categories) != 1 || e.Categories[0].Name != entry.CatHealth {
		t.Fatalf("j-cold-dirty not restored: %+v", e)
	}
}

func TestCollectDirtySourceIDsUnmasksNestedNonWorkMembers(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	// Parent has its own cat:health masking a nested member with domain=life;
	// single-pass collection must gather BOTH parent and nested member so pass 2 is 0-change idempotent.
	st.S.Entries["m-life"] = &entry.Entry{
		ID: "m-life", Facet: entry.World, Grain: entry.Action, Status: entry.Stable,
		Domain: entry.Life, Text: "work note wrongly labeled life", First: "2026-12-20", Last: "2026-12-20",
	}
	st.S.Entries["p-parent"] = &entry.Entry{
		ID: "p-parent", Facet: entry.World, Grain: entry.Action, Status: entry.Stable,
		Domain: entry.Work, Categories: []entry.Category{{Name: entry.CatHealth, By: entry.ByModel}},
		Members: []string{"m-life"},
		Text:    "work parent with masked member", First: "2026-12-20", Last: "2026-12-20",
	}
	if err := st.Save(); err != nil {
		t.Fatalf("save: %v", err)
	}
	fm := &fakeRelabelModel{verdicts: map[string]relabelDecision{
		"p-parent": {Verdict: entry.Work, Reason: "work"},
		"m-life":   {Verdict: entry.Work, Reason: "work"},
	}}
	opts := DomainRelabelOptions{Direction: "both", MarkComplete: true, Model: fm}
	r1, _, err := RelabelStoreDomains(context.Background(), st, opts)
	if err != nil || r1.TotalChanges != 2 {
		t.Fatalf("pass 1 want 2 changes, got %+v err=%v", r1, err)
	}
	r2, _, err := RelabelStoreDomains(context.Background(), st, opts)
	if err != nil || r2.TotalChanges != 0 || r2.Applied {
		t.Fatalf("pass 2 want strict 0-change idempotency, got %+v err=%v", r2, err)
	}
}

func TestRelabelGuardrailNotSkippedAndApplyMappingIdempotentRollback(t *testing.T) {
	restore := store.SetColdTierMinEntriesForTest(1)
	defer restore()

	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	// Guardrail-exempt entry must NOT be skipped during relabeling.
	st.S.Entries["i-guard"] = &entry.Entry{
		ID: "i-guard", Facet: entry.Interaction, Grain: entry.Action, Status: entry.Stable,
		Type: entry.LedgerKindGuardrail, GuardrailExempt: true, Flags: []string{entry.FlagGuardrailExempt},
		Domain: entry.Work, Text: "personal spiritual boundary guardrail", First: "2026-12-20", Last: "2026-12-20",
	}
	st.S.Entries["w-cold"] = &entry.Entry{
		ID: "w-cold", Facet: entry.World, Grain: entry.Action, Status: entry.Candidate,
		Domain: entry.Work, Text: "cold personal family detail", First: "2026-06-01", Last: "2026-06-01",
	}
	if err := st.Save(); err != nil {
		t.Fatalf("save: %v", err)
	}
	if err := st.Retier("2026-12-26"); err != nil {
		t.Fatalf("retier: %v", err)
	}

	fm := &fakeRelabelModel{verdicts: map[string]relabelDecision{
		"i-guard": {Verdict: entry.Life, Categories: []string{entry.CatEmotion}, Reason: "personal_boundary"},
		"w-cold":  {Verdict: entry.Life, Categories: []string{entry.CatRelationships}, Reason: "family"},
	}}
	dryRep, mapping, err := RelabelStoreDomains(context.Background(), st, DomainRelabelOptions{
		DryRun: true, IncludeCold: true, Direction: "both", MarkComplete: true, Model: fm,
	})
	if err != nil || dryRep.TotalChanges != 2 || dryRep.Applied {
		t.Fatalf("dry-run want 2 changes incl. guardrail, got %+v err=%v", dryRep, err)
	}

	// Apply locked mapping with zero model calls.
	ap1, err := ApplyDomainRelabelMapping(st, mapping, false)
	if err != nil || !ap1.Applied || ap1.HotChanges != 1 || ap1.ColdChanges != 1 || st.S.DomainRelabelVersion != 1 {
		t.Fatalf("apply-mapping pass 1: %+v err=%v", ap1, err)
	}
	if st.S.Entries["i-guard"].Domain != entry.Life {
		t.Fatalf("i-guard not relabeled: %+v", st.S.Entries["i-guard"])
	}
	if ce := st.S.ColdEntryByID("w-cold"); ce == nil || ce.Domain != entry.Life {
		t.Fatalf("w-cold not relabeled: %+v", ce)
	}

	// Repeat apply-mapping must be strictly idempotent (0 changes, applied=false).
	ap2, err := ApplyDomainRelabelMapping(st, mapping, false)
	if err != nil || ap2.Applied || ap2.TotalChanges != 0 {
		t.Fatalf("apply-mapping pass 2 want 0 changes, got %+v err=%v", ap2, err)
	}

	// Rollback restores exact pre-relabel state.
	hr, cr, changed, err := RollbackStoreDomainRelabel(st, mapping)
	if err != nil || !changed || hr != 1 || cr != 1 || st.S.DomainRelabelVersion != 0 {
		t.Fatalf("rollback: hr=%d cr=%d changed=%v ver=%d err=%v", hr, cr, changed, st.S.DomainRelabelVersion, err)
	}
	if st.S.Entries["i-guard"].Domain != entry.Work {
		t.Fatalf("i-guard not restored: %+v", st.S.Entries["i-guard"])
	}
	if ce := st.S.ColdEntryByID("w-cold"); ce == nil || ce.Domain != entry.Work {
		t.Fatalf("w-cold not restored: %+v", ce)
	}
}
