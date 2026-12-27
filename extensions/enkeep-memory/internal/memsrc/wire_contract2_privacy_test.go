package memsrc

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/store"
)

// TestSealPageResult_DropsUnclassifiedAndLogsSanitized proves that sealPageResult
// drops PrivacyUnset(0) on BOTH unfiltered full sync and scene-filtered reads,
// emits one content-free log line (count + entry kind/type only, never text),
// strips Standing on non-work entries, and sets accurate Domain.
func TestSealPageResult_DropsUnclassifiedAndLogsSanitized(t *testing.T) {
	var logs []string
	origLog := logUnclassifiedDrop
	logUnclassifiedDrop = func(format string, args ...any) {
		logs = append(logs, fmt.Sprintf(format, args...))
	}
	t.Cleanup(func() { logUnclassifiedDrop = origLog })

	raw := rawPageResult{
		entries: []Entry{
			{ID: "u1", Text: "SECRET_UNCLASSIFIED_BODY_1", Layer: WireLayerFact, PrivacyTier: entry.PrivacyUnset},
			{ID: "u2", Text: "SECRET_UNCLASSIFIED_BODY_2", Facet: string(entry.World), PrivacyTier: entry.PrivacyUnset},
			{ID: "w1", Text: "work item", Domain: WireDomainWork, Standing: true, PrivacyTier: entry.PrivacyWorkOrGeneral},
			{ID: "l1", Text: "life item", Domain: WireDomainWork, Standing: true, PrivacyTier: entry.PrivacyOwnerLife},
			{ID: "h1", Text: "health item", Domain: WireDomainWork, Standing: true, PrivacyTier: entry.PrivacyOwnerHealth},
		},
		tagged: true,
	}

	// Unfiltered full sync: drops PrivacyUnset(0), strips Standing on life/health, stamps accurate Domain.
	res := sealPageResult(raw, Params{Contribution: "memory", Limit: 20})
	if len(res.Entries) != 3 {
		t.Fatalf("full sync entries=%d want 3: %+v", len(res.Entries), res.Entries)
	}
	for _, x := range res.Entries {
		if x.ID == "u1" || x.ID == "u2" {
			t.Fatalf("unclassified entry leaked: %+v", x)
		}
		if x.ID == "l1" && (x.Standing || x.Domain != WireDomainLife) {
			t.Fatalf("life entry not normalized on full sync: %+v", x)
		}
		if x.ID == "h1" && (x.Standing || x.Domain != WireDomainHealth) {
			t.Fatalf("health entry not normalized on full sync: %+v", x)
		}
	}
	if len(logs) != 1 {
		t.Fatalf("expected 1 sanitized drop log line, got %d: %v", len(logs), logs)
	}
	if !strings.Contains(logs[0], "dropped 2") || !strings.Contains(logs[0], "fact=1") || !strings.Contains(logs[0], "world=1") {
		t.Fatalf("unexpected drop log format: %q", logs[0])
	}
	if strings.Contains(logs[0], "SECRET_UNCLASSIFIED_BODY") {
		t.Fatalf("drop log leaked entry content: %q", logs[0])
	}

	// Scene-filtered work_space: drops PrivacyUnset(0), life, health; keeps only work.
	logs = nil
	resWork := sealPageResult(raw, Params{Contribution: "memory", Limit: 20, CallerScene: entry.SceneWorkSpace, Domain: WireDomainGeneral})
	if len(resWork.Entries) != 1 || resWork.Entries[0].ID != "w1" {
		t.Fatalf("work_space leaked non-work entries: %+v", resWork.Entries)
	}
	if len(logs) != 1 {
		t.Fatalf("expected 1 drop log on scene read, got %v", logs)
	}
}

// TestStandingEntriesWithContext_SealsLifeHealthAndUnset proves StandingEntriesWithContext
// never emits life, health, or unclassified entries.
func TestStandingEntriesWithContext_SealsLifeHealthAndUnset(t *testing.T) {
	ev := []entry.Evidence{{Role: "user", Who: entry.WhoSelf, Day: "2026-12-20", Quote: "direct"}}
	days := []string{"2026-12-18", "2026-12-20"}
	st := &store.State{
		DomainRelabelVersion: 1,
		Entries: map[string]*entry.Entry{
			"st-work": {
				ID: "st-work", Facet: entry.Interaction, Grain: entry.Action, Status: entry.Stable, Domain: entry.Work,
				Text: "Keep deploy logs structured.", Choice: "Keep deploy logs structured.",
				Impact: entry.Impact{Moment: "every_turn", Action: "keep deploy logs structured"},
				Count:  4, Sessions: 3, ActiveDays: days, Evidence: ev, Pinned: true, Last: "2026-12-20",
			},
			"st-life": {
				ID: "st-life", Facet: entry.Interaction, Grain: entry.Action, Status: entry.Stable, Domain: entry.Life,
				Text: "Keep family dinner evening free.", Choice: "Protect family dinner.",
				Impact: entry.Impact{Moment: "every_turn", Action: "protect family dinner"},
				Count:  4, Sessions: 3, ActiveDays: days, Evidence: ev, Pinned: true, Last: "2026-12-20",
			},
			"st-health": {
				ID: "st-health", Facet: entry.Interaction, Grain: entry.Action, Status: entry.Stable, Domain: entry.Health,
				Text: "Track sleep recovery before workouts.", Choice: "Check sleep recovery.",
				Impact: entry.Impact{Moment: "every_turn", Action: "check sleep recovery"},
				Count:  4, Sessions: 3, ActiveDays: days, Evidence: ev, Pinned: true, Last: "2026-12-20",
			},
		},
	}
	got, err := StandingEntriesWithContext(context.Background(), st, nil, nil, Params{Contribution: "memory", ResidentBytes: 16384})
	if err != nil {
		t.Fatalf("StandingEntriesWithContext: %v", err)
	}
	sawWork := false
	for _, x := range got {
		if x.ID == "st-work" {
			sawWork = true
		}
		if x.ID == "st-life" || x.ID == "st-health" || x.PrivacyTier != entry.PrivacyWorkOrGeneral {
			t.Fatalf("StandingEntriesWithContext leaked non-work/unset entry: %+v", x)
		}
	}
	if !sawWork {
		t.Fatalf("StandingEntriesWithContext dropped work entry: %+v", got)
	}
	// Direct sealStandingEntries drops PrivacyUnset(0), life, health.
	sealed := sealStandingEntries(rawStandingEntries{
		{ID: "u", PrivacyTier: entry.PrivacyUnset},
		{ID: "l", PrivacyTier: entry.PrivacyOwnerLife},
		{ID: "h", PrivacyTier: entry.PrivacyOwnerHealth},
		{ID: "w", PrivacyTier: entry.PrivacyWorkOrGeneral},
	})
	if len(sealed) != 1 || sealed[0].ID != "w" {
		t.Fatalf("sealStandingEntries=%+v want only [w]", sealed)
	}
}

// TestSelfCardSurface_DiskReloadAndSceneMatrix proves pageWithSelfCardSurface
// recomputes PrivacyTier after JSON disk reload (where json:"-" resets PrivacyTier to 0)
// and enforces scene privacy across work_space, dev_agent_handoff, owner_main, and full sync.
func TestSelfCardSurface_DiskReloadAndSceneMatrix(t *testing.T) {
	ev := []entry.Evidence{{Role: "user", Who: entry.WhoSelf, Day: "2026-12-20", Quote: "direct"}}
	days := []string{"2026-12-18", "2026-12-20"}
	st := &store.State{
		DomainRelabelVersion: 1,
		Entries: map[string]*entry.Entry{
			"sc-work":   {ID: "sc-work", Facet: entry.World, Status: entry.Stable, Domain: entry.Work, Text: "Synthetic selfcard work tokscwork", Count: 3, Sessions: 2, ActiveDays: days, Evidence: ev, Last: "2026-12-20"},
			"sc-life":   {ID: "sc-life", Facet: entry.World, Status: entry.Stable, Domain: entry.Life, Text: "Synthetic selfcard life toksclife", Count: 3, Sessions: 2, ActiveDays: days, Evidence: ev, Last: "2026-12-20"},
			"sc-health": {ID: "sc-health", Facet: entry.World, Status: entry.Stable, Domain: entry.Health, Text: "Synthetic selfcard health tokschealth", Count: 3, Sessions: 2, ActiveDays: days, Evidence: ev, Last: "2026-12-20"},
		},
	}
	surf := CompileSelfCardSurface(SurfaceCompileInput{
		AsOfDay: "2026-12-20",
		Lang:    "en",
		CoreCandidates: []Candidate{
			{ID: "sc-work", Text: "Synthetic selfcard work tokscwork", Facet: string(entry.World)},
			// Simulate stale/poisoned frozen surface carrying life/health entries from disk:
			{ID: "sc-life", Text: "Synthetic selfcard life toksclife", Facet: string(entry.World)},
			{ID: "sc-health", Text: "Synthetic selfcard health tokschealth", Facet: string(entry.World)},
		},
	})
	// Simulate disk JSON reload: PrivacyTier has json:"-" so every entry reloads with PrivacyTier == 0.
	rawJSON, err := json.Marshal(surf)
	if err != nil {
		t.Fatalf("marshal surface: %v", err)
	}
	var reloaded SelfCardSurface
	if err := json.Unmarshal(rawJSON, &reloaded); err != nil {
		t.Fatalf("unmarshal surface: %v", err)
	}
	if len(reloaded.Entries) == 0 || reloaded.Entries[0].PrivacyTier != entry.PrivacyUnset {
		t.Fatalf("expected disk reload to reset PrivacyTier to 0, got %+v", reloaded.Entries)
	}

	// Non-owner scenes MUST receive only sc-work (0 life, 0 health, 0 standing private items).
	for _, scene := range []string{entry.SceneWorkSpace, entry.SceneDevAgentHandoff, entry.SceneOutward, entry.SceneLockscreenPush, entry.SceneThirdPartyExt, "unknown_scene"} {
		res, _, err := HubPageWith(st, nil, nil, Params{
			Contribution: "memory", Limit: 50, CallerScene: scene, Domain: WireDomainGeneral,
			SelfCardSurface: &reloaded,
		})
		if err != nil {
			t.Fatalf("HubPageWith(%s): %v", scene, err)
		}
		var sawWork bool
		for _, x := range res.Entries {
			if x.ID == "sc-work" {
				sawWork = true
			}
			if x.ID == "sc-life" || x.ID == "sc-health" {
				t.Fatalf("selfcard_atlas scene=%s leaked %s: %+v", scene, x.ID, x)
			}
		}
		if !sawWork {
			t.Fatalf("selfcard_atlas scene=%s dropped sc-work (got %d entries)", scene, len(res.Entries))
		}
	}

	// Owner scene receives sc-life and sc-health on demand, NEVER standing.
	resOwner, _, err := HubPageWith(st, nil, nil, Params{
		Contribution: "memory", Limit: 50, CallerScene: entry.SceneOwnerMain, Domain: WireDomainGeneral,
		SelfCardSurface: &reloaded,
	})
	if err != nil {
		t.Fatalf("HubPageWith(owner_main): %v", err)
	}
	var gotLife, gotHealth bool
	for _, x := range resOwner.Entries {
		if x.ID == "sc-life" {
			gotLife = true
			if x.Standing {
				t.Fatalf("selfcard_atlas owner_main kept Standing=true on sc-life: %+v", x)
			}
		}
		if x.ID == "sc-health" {
			gotHealth = true
			if x.Standing {
				t.Fatalf("selfcard_atlas owner_main kept Standing=true on sc-health: %+v", x)
			}
		}
	}
	if !gotLife || !gotHealth {
		t.Fatalf("selfcard_atlas owner_main missing life=%v health=%v", gotLife, gotHealth)
	}
}

// TestPortraitOverview_N2_WithAndWithoutBioSentences proves N2:
//   - With BioSentences: life/health sentences are stripped pre-synthesis while public sentences stay in work_space.
//   - Without BioSentences (legacy plain-text BioOverview): tagged PrivacyOwnerLife / PrivacyOwnerHealth so
//     non-owner scenes drop the entire block while owner_main still retrieves it on demand.
func TestPortraitOverview_N2_WithAndWithoutBioSentences(t *testing.T) {
	st := &store.State{DomainRelabelVersion: 1, Entries: map[string]*entry.Entry{}}

	// Case A: BioSentences present — private sentence stripped pre-synthesis, public sentence kept.
	extrasWithSents := []Extra{{
		Portrait: &entry.PortraitExportView{
			GeneratedAt: "2026-12-20T08:00:00Z",
			DataThrough: "2026-12-20",
			BioOverview: "Builds distributed systems. Enjoys weekend pottery. Tracks blood pressure weekly.",
			BioSentences: []entry.PortraitBioSentence{
				{Text: "Builds distributed systems.", ClaimIDs: []string{"c-work"}},
				{Text: "Enjoys weekend pottery.", ClaimIDs: []string{"c-nwi"}},
				{Text: "Tracks blood pressure weekly.", ClaimIDs: []string{"c-health"}},
			},
			Claims: []entry.PortraitExportClaim{
				{ID: "c-work", Dimension: entry.PortraitDimIdentityStage, Status: entry.PortraitStatusConfirmed, Text: "Builds distributed systems", UpdatedAt: "2026-12-20"},
				{ID: "c-nwi", Dimension: entry.PortraitDimNonWorkInterests, Status: entry.PortraitStatusConfirmed, Text: "Enjoys weekend pottery", UpdatedAt: "2026-12-20"},
				{ID: "c-health", Dimension: entry.PortraitDimHealthLifestyle, Status: entry.PortraitStatusConfirmed, Text: "Tracks blood pressure weekly", UpdatedAt: "2026-12-20"},
			},
		},
	}}
	resA, _, err := HubPageWith(st, nil, extrasWithSents, Params{Contribution: "memory", Limit: 50, CallerScene: entry.SceneWorkSpace, Domain: WireDomainGeneral})
	if err != nil {
		t.Fatalf("HubPageWith BioSentences: %v", err)
	}
	var foundOvA *Entry
	for i := range resA.Entries {
		if resA.Entries[i].ID == "portrait:overview" {
			foundOvA = &resA.Entries[i]
		}
	}
	if foundOvA == nil || !strings.Contains(foundOvA.Text, "distributed systems") {
		t.Fatalf("portrait:overview missing public sentence: %+v", foundOvA)
	}
	if strings.Contains(foundOvA.Text, "pottery") || strings.Contains(foundOvA.Text, "blood pressure") {
		t.Fatalf("N2: portrait:overview leaked private sentence in work_space: %q", foundOvA.Text)
	}

	// Case B: Legacy plain-text BioOverview without BioSentences — dropped in work_space, allowed in owner_main.
	extrasLegacy := []Extra{{
		Portrait: &entry.PortraitExportView{
			GeneratedAt: "2026-12-20T08:00:00Z",
			DataThrough: "2026-12-20",
			BioOverview: "Legacy untraceable summary mentioning family travel and sleep clinic.",
			Claims: []entry.PortraitExportClaim{
				{ID: "c-health", Dimension: entry.PortraitDimHealthLifestyle, Status: entry.PortraitStatusConfirmed, Text: "Follows sleep recovery routine", UpdatedAt: "2026-12-20"},
			},
		},
	}}
	for _, scene := range []string{entry.SceneWorkSpace, entry.SceneDevAgentHandoff, entry.SceneOutward, entry.SceneLockscreenPush, entry.SceneThirdPartyExt, ""} {
		resB, _, err := HubPageWith(st, nil, extrasLegacy, Params{Contribution: "memory", Limit: 50, CallerScene: scene, Domain: WireDomainGeneral})
		if err != nil {
			t.Fatalf("HubPageWith legacy BioOverview(%s): %v", scene, err)
		}
		for _, x := range resB.Entries {
			if x.ID == "portrait:overview" {
				t.Fatalf("N2: legacy BioOverview leaked into scene=%q: %+v", scene, x)
			}
		}
	}
	resOwner, _, err := HubPageWith(st, nil, extrasLegacy, Params{Contribution: "memory", Limit: 50, CallerScene: entry.SceneOwnerMain, Domain: WireDomainGeneral})
	if err != nil {
		t.Fatalf("HubPageWith legacy BioOverview(owner_main): %v", err)
	}
	var sawOwnerOv bool
	for _, x := range resOwner.Entries {
		if x.ID == "portrait:overview" {
			sawOwnerOv = true
			if x.Domain != WireDomainHealth || x.Standing {
				t.Fatalf("legacy BioOverview with health claim expected domain=health Standing=false, got %+v", x)
			}
		}
	}
	if !sawOwnerOv {
		t.Fatal("legacy BioOverview missing on owner_main on-demand read")
	}
}

func TestFilterHotRecallItems_PreservesUpdatedPrivacyTier(t *testing.T) {
	items := []RecallItem{
		{ID: "hot-1", Kind: RecallKindEntityFact, Domain: WireDomainWork, Text: "Synthetic migrated entry.", PrivacyTier: RecallPrivacyPublicOrWork},
	}
	got := filterHotRecallItems(items, func(it RecallItem) (RecallItem, bool) {
		it.PrivacyTier = RecallPrivacyOwnerHealth
		it.Domain = WireDomainHealth
		return it, true
	})
	if len(got) != 1 {
		t.Fatalf("expected 1 item, got %d", len(got))
	}
	if got[0].PrivacyTier != RecallPrivacyOwnerHealth || got[0].Domain != WireDomainHealth {
		t.Fatalf("filterHotRecallItems dropped PrivacyTier/Domain update: got %+v", got[0])
	}
	// Verify original slice was not mutated in place.
	if items[0].PrivacyTier != RecallPrivacyPublicOrWork || items[0].Domain != WireDomainWork {
		t.Fatalf("filterHotRecallItems mutated backing slice in place: %+v", items[0])
	}
}

