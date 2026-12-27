package ledger

import (
	"testing"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
)

func TestStampPrivacyTiers_L2AndO4(t *testing.T) {
	tiers := map[string]entry.PrivacyTier{
		"e-work":   entry.PrivacyWorkOrGeneral,
		"e-life":   entry.PrivacyOwnerLife,
		"e-health": entry.PrivacyOwnerHealth,
	}
	lookup := func(id string) (entry.PrivacyTier, bool) { t, ok := tiers[id]; return t, ok }

	rules := []*LedgerRule{
		{ID: "lr-mixed-health", Status: StatusHard, Origin: "extracted", EvidenceIDs: []string{"e-work", "e-health"}, Text: "always verify outputs"},
		{ID: "lr-user-mixed-health", Status: StatusActive, Origin: "user_authored", EvidenceIDs: []string{"e-work", "e-health"}, Text: "track personal metrics"},
		{ID: "lr-mixed-life", Status: StatusHard, Origin: "extracted", EvidenceIDs: []string{"e-work", "e-life"}, Text: "keep responses concise"},
		{ID: "lr-user-unbacked", Status: StatusActive, Origin: "user_authored", EvidenceIDs: []string{"syn:manual-1"}, Text: "run tests before push"},
		{ID: "lr-auto-unbacked", Status: StatusActive, Origin: "extracted", EvidenceIDs: []string{"syn:auto-1"}, Text: "auto extracted rule"},
	}
	StampPrivacyTiers(rules, lookup, 1, nil)

	want := []entry.PrivacyTier{
		entry.PrivacyOwnerHealth,
		entry.PrivacyOwnerHealth,
		entry.PrivacyWorkOrGeneral,
		entry.PrivacyWorkOrGeneral,
		entry.PrivacyOwnerLife,
	}
	for i, r := range rules {
		if r.PrivacyTier != want[i] {
			t.Errorf("rule %s PrivacyTier = %q, want %q", r.ID, r.PrivacyTier, want[i])
		}
	}
}
