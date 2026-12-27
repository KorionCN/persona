package people

import (
	"reflect"
	"testing"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
)

func TestExportPersonPortraitWithPrivacy_O5SeparateTiersAndZeroOutputChange(t *testing.T) {
	card := &Card{
		Person: "person:alex",
		Name:   "Alex",
		Parts: map[string][]Line{
			SecFacts:    {{ID: "p-work-fact", Text: "Tech lead on storage engine", Last: "2026-12-20"}},
			SecUserEval: {{ID: "p-life-eval", Text: "Private personal remark", Last: "2026-12-20", UserEdited: true}},
			SecInferred: {{ID: "p-health-inf", Text: "Health-related personal note", Last: "2026-12-20", Evidence: 1}},
		},
	}
	tiers := map[string]entry.PrivacyTier{
		"p-work-fact":  entry.PrivacyWorkOrGeneral,
		"p-life-eval":  entry.PrivacyOwnerLife,
		"p-health-inf": entry.PrivacyOwnerHealth,
	}
	lookup := func(id string) (entry.PrivacyTier, bool) { t, ok := tiers[id]; return t, ok }

	base := ExportPersonPortrait(card, "en")
	got := ExportPersonPortraitWithPrivacy(card, "en", lookup)

	// O5: work facts stay work_or_general while private evaluations carry owner_health independently.
	if got.FactPrivacyTier != entry.PrivacyWorkOrGeneral {
		t.Fatalf("O5 FactPrivacyTier = %q, want %q", got.FactPrivacyTier, entry.PrivacyWorkOrGeneral)
	}
	if got.PrivatePrivacyTier != entry.PrivacyOwnerHealth {
		t.Fatalf("O5 PrivatePrivacyTier = %q, want %q", got.PrivatePrivacyTier, entry.PrivacyOwnerHealth)
	}

	// Clearing the new metadata fields leaves the exported struct identical to ExportPersonPortrait.
	gotCopy := got
	gotCopy.FactPrivacyTier = ""
	gotCopy.PrivatePrivacyTier = ""
	if !reflect.DeepEqual(gotCopy, base) {
		t.Fatalf("ExportPersonPortraitWithPrivacy altered export fields:\n got=%+v\nwant=%+v", gotCopy, base)
	}

	// Private channel (SecUserEval/SecInferred) never drops below owner_life even when backed by work entries.
	workOnlyCard := &Card{
		Person: "person:jordan",
		Name:   "Jordan",
		Parts: map[string][]Line{
			SecFacts:    {{ID: "p-work-fact", Text: "Backend engineer", Last: "2026-12-20"}},
			SecUserEval: {{ID: "p-work-fact", Text: "Personal impression", Last: "2026-12-20", UserEdited: true}},
		},
	}
	gotWork := ExportPersonPortraitWithPrivacy(workOnlyCard, "en", lookup)
	if gotWork.FactPrivacyTier != entry.PrivacyWorkOrGeneral {
		t.Fatalf("workOnlyCard FactPrivacyTier = %q, want %q", gotWork.FactPrivacyTier, entry.PrivacyWorkOrGeneral)
	}
	if gotWork.PrivatePrivacyTier != entry.PrivacyOwnerLife {
		t.Fatalf("workOnlyCard PrivatePrivacyTier = %q, want %q (never work_or_general)", gotWork.PrivatePrivacyTier, entry.PrivacyOwnerLife)
	}
}
