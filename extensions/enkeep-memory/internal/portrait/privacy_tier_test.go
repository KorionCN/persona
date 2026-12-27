package portrait

import (
	"testing"
	"time"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/store"
)

func TestPortraitPrivacyTiers_L5AndZeroOutputChange(t *testing.T) {
	st := &store.State{
		DomainRelabelVersion: 1,
		Entries: map[string]*entry.Entry{
			"e-work": {
				ID: "e-work", Facet: entry.Persona, Grain: entry.Class, Status: entry.Stable, Domain: entry.Work,
				Text: "prefers small focused pull requests with clear tests", Count: 3, Last: "2026-12-20",
				Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chat/1", Day: "2026-12-20", Who: entry.WhoSelf, Quote: "keep PRs small"}},
			},
			"e-hobby": {
				ID: "e-hobby", Facet: entry.Persona, Grain: entry.Class, Status: entry.Stable, Domain: entry.Life,
				Text: "enjoys weekend landscape photography", Count: 3, Last: "2026-12-20",
				Evidence: []entry.Evidence{{Source: entry.SrcAssistant, Ref: "chat/2", Day: "2026-12-20", Who: entry.WhoSelf, Quote: "shooting landscapes on Sunday"}},
			},
		},
	}
	opts := BuildOptions{Now: time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC), Lang: "en"}
	baseline := Build(st, opts)

	idx, err := store.BuildPrivacyIndex(st, nil)
	if err != nil {
		t.Fatalf("BuildPrivacyIndex: %v", err)
	}
	st.SetPrivacyIndex(idx)
	stamped := Build(st, opts)

	// PR 1 must not alter any outbound portrait output (BioOverview, BioSentences, BasisHash, counts).
	if stamped.BioOverview != baseline.BioOverview || stamped.BasisHash != baseline.BasisHash ||
		stamped.ConfirmedCount != baseline.ConfirmedCount || stamped.SensitiveCount != baseline.SensitiveCount {
		t.Fatalf("portrait output changed after stamping PrivacyTier: baseline=%+v stamped=%+v", baseline, stamped)
	}

	// L5: non_work_interests claim is classified owner_life; self claimID and ledgerRef resolve cleanly.
	ruleLookup := func(id string) (entry.PrivacyTier, bool) {
		if id == "lr-1" {
			return entry.PrivacyWorkOrGeneral, true
		}
		return entry.PrivacyUnset, false
	}
	cHobby := PortraitClaim{ID: "cl-hobby", Dimension: entry.PortraitDimNonWorkInterests, EvidenceIDs: []string{"cl-hobby", "e-work"}}
	if got, _ := ComputeClaimPrivacyTier(cHobby, idx.Lookup, ruleLookup, 1, nil); got != entry.PrivacyOwnerLife {
		t.Fatalf("L5 non_work_interests claim = %q, want %q", got, entry.PrivacyOwnerLife)
	}
	cRuleOnly := PortraitClaim{ID: "cl-rule", Dimension: entry.PortraitDimGuardrails, LedgerRef: "lr-1", EvidenceIDs: []string{"cl-rule", "lr-1"}}
	if got, _ := ComputeClaimPrivacyTier(cRuleOnly, idx.Lookup, ruleLookup, 1, nil); got != entry.PrivacyWorkOrGeneral {
		t.Fatalf("rule-backed claim = %q, want %q", got, entry.PrivacyWorkOrGeneral)
	}
}
