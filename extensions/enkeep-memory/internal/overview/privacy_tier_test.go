package overview

import (
	"testing"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
)

func TestStampPrivacyTiers_O2AndWorkMethodMixed(t *testing.T) {
	tiers := map[string]entry.PrivacyTier{
		"cold-work": entry.PrivacyWorkOrGeneral,
		"e-life":    entry.PrivacyOwnerLife,
		"e-health":  entry.PrivacyOwnerHealth,
	}
	lookup := func(id string) (entry.PrivacyTier, bool) { t, ok := tiers[id]; return t, ok }

	patterns := []*Pattern{
		{ID: "ov:cold-work", Facet: string(entry.Workflow), EvidenceIDs: []string{"cold-work"}},
		{ID: "ov:wm-mixed", Facet: string(entry.Workflow), EvidenceIDs: []string{"cold-work", "e-life"}},
		{ID: "ov:world-mixed", Facet: string(entry.World), EvidenceIDs: []string{"cold-work", "e-life"}},
		{ID: "ov:wm-health", Facet: string(entry.Tools), EvidenceIDs: []string{"cold-work", "e-health"}},
		{ID: "ov:dangling", Facet: string(entry.Workflow), EvidenceIDs: []string{"missing-id"}},
	}
	StampPrivacyTiers(patterns, lookup, 1, nil)

	want := []entry.PrivacyTier{
		entry.PrivacyWorkOrGeneral,
		entry.PrivacyWorkOrGeneral,
		entry.PrivacyOwnerLife,
		entry.PrivacyOwnerHealth,
		entry.PrivacyOwnerLife,
	}
	for i, p := range patterns {
		if p.PrivacyTier != want[i] {
			t.Errorf("pattern %s PrivacyTier = %q, want %q", p.ID, p.PrivacyTier, want[i])
		}
	}
	if _, _, mixed := ComputePatternPrivacyTier(patterns[1], lookup, 1, nil); !mixed {
		t.Errorf("work-method mixed work+life pattern should set mixed=true for blind audit")
	}
}
