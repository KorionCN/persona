package main

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/analogy"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/curate"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/memsrc"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/overview"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/profile"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/store"
)

// TestExitInventory_AllEndpointsRegistered enforces that EVERY RPC method in
// memory_source.go and EVERY MCP tool in tools.go is explicitly accounted for
// in the privacy exit inventory. Adding a new memory RPC method or MCP tool
// without registering and testing it here fails CI immediately.
func TestExitInventory_AllEndpointsRegistered(t *testing.T) {
	knownMemoryRPC := map[string]string{
		"entries":         "data_exit: tested by TestScenePrivacyMatrix_AllExits (scene + full_sync)",
		"recall":          "data_exit: tested by TestScenePrivacyMatrix_AllExits (turn_open/phase_shift/tool_error/miss_retry/live/sidecars)",
		"tension_brief":   "data_exit: tested by TestScenePrivacyMatrix_AllExits (work-only without platform caller_scene)",
		"ledger_feedback": "write_only: feedback recording only, emits no memory items",
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "memory_source.go", nil, 0)
	if err != nil {
		t.Fatalf("parse memory_source.go: %v", err)
	}
	foundRPC := map[string]bool{}
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "memory" || fn.Body == nil {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			sw, ok := n.(*ast.SwitchStmt)
			if !ok {
				return true
			}
			ident, ok := sw.Tag.(*ast.Ident)
			if !ok || ident.Name != "method" {
				return true
			}
			for _, stmt := range sw.Body.List {
				cc, ok := stmt.(*ast.CaseClause)
				if !ok {
					continue
				}
				for _, expr := range cc.List {
					lit, ok := expr.(*ast.BasicLit)
					if !ok || lit.Kind != token.STRING {
						continue
					}
					name, err := strconv.Unquote(lit.Value)
					if err == nil {
						foundRPC[name] = true
					}
				}
			}
			return false
		})
	}
	if len(foundRPC) == 0 {
		t.Fatal("failed to discover memory.* switch cases in memory_source.go")
	}
	for m := range foundRPC {
		if _, ok := knownMemoryRPC[m]; !ok {
			t.Errorf("unregistered memory.%s RPC method: register it in TestExitInventory_AllEndpointsRegistered and add matrix coverage", m)
		}
	}
	for m := range knownMemoryRPC {
		if !foundRPC[m] {
			t.Errorf("stale memory.%s entry in inventory (removed from memory_source.go)", m)
		}
	}

	knownMCPTools := map[string]string{
		"enkeep_tension_brief":    "data_exit: tested by TestScenePrivacyMatrix_AllExits (agent is_owner_private_space ignored)",
		"enkeep_rerun_status":     "ops_control: rerun progress counters only",
		"enkeep_resettle_preview": "ops_control: settlement state counters only",
		"enkeep_seed_status":      "ops_control: seed import status counters only",
		"enkeep_seed_preview":     "ops_control: echoes caller-supplied seed preview only",
		"enkeep_overview_status":  "ops_control: periodic overview pattern counts/status",
		"enkeep_rule_list":        "hub_rulebook: reads hub-managed rulebooks directly",
		"enkeep_rulebook_render":  "hub_rulebook: renders hub-managed rulebook directly",
		"enkeep_rerun":            "write_only: queues past days for rerun",
		"enkeep_resettle":         "write_only: resettles entry statuses",
		"enkeep_seed_import":      "write_only: imports caller-supplied seeds",
		"enkeep_mark_wrong":       "write_only: marks entries wrong",
		"enkeep_overview_run":     "write_only: triggers periodic overview run",
		"enkeep_people_manage":    "write_only: manages focus roster/aliases",
		"enkeep_rule_upsert":      "write_only: writes hub-managed rulebook",
		"enkeep_rule_retire":      "write_only: retires hub-managed rulebook rule",
		"enkeep_rule_import":      "write_only: imports hub-managed rulebook rules",
	}
	foundTools := map[string]bool{}
	for _, tl := range append(append([]tool(nil), readTools...), writeTools...) {
		foundTools[tl.Name] = true
		if _, ok := knownMCPTools[tl.Name]; !ok {
			t.Errorf("unregistered MCP tool %q: register it in TestExitInventory_AllEndpointsRegistered and add matrix coverage", tl.Name)
		}
	}
	for name := range knownMCPTools {
		if !foundTools[name] {
			t.Errorf("stale MCP tool %q in inventory (removed from tools.go)", name)
		}
	}
}

// TestScenePrivacyMatrix_AllReadPaths proves the complete exit x scene x content x relabel matrix:
//   - All 8 canonical caller scenes + missing + unknown
//   - 3 content tiers (work, life, health) + strict domain=life/health separation (B5)
//   - Both relabeled (DomainRelabelVersion=1) and unrelabeled (DomainRelabelVersion=0, catches M6)
//   - Standing (curated entries + Ledger + Portrait non_work_interests + L1 Overview + Seg 4 Catalog, catches B1/M3/M5)
//   - memory.entries (scene reads + unfiltered full sync Hub sensitive categories + conflicting work+health, catches B2/B3/M4)
//   - memory.recall (turn_open, phase_shift, tool_error + restoredLiveToolErrorCandidates, live inverted index + 1->0 invalidation, miss_retry expand, sidecar validateHotRecallItem, catches M1/M2/M6/M7)
//   - Profile summary synthesis (pre-synthesis exclusion of life/health, catches B1)
//   - Weekly report + due commitments + overview lockscreen push (catches B4)
//   - memory.tension_brief / enkeep_tension_brief (untrusted is_owner_private_space ignored, catches B4)
func TestScenePrivacyMatrix_AllReadPaths(t *testing.T) {
	ev := []entry.Evidence{{Role: "user", Who: entry.WhoSelf, Day: "2026-12-20", Quote: "direct owner statement"}}
	days := []string{"2026-12-18", "2026-12-20"}

	for _, relabelVer := range []int{1, 0} {
		relabelName := "relabeled_v1"
		if relabelVer == 0 {
			relabelName = "unrelabeled_v0"
		}
		t.Run(relabelName, func(t *testing.T) {
			healthEntry := &entry.Entry{
				ID: "e-health-item", Facet: entry.World, Status: entry.Stable, Domain: entry.Health,
				Categories: []entry.Category{{Name: entry.CatHealth, By: entry.ByModel}},
				Text:       "Synthetic wellness tokenzhealth sleep recovery metric.",
				Impact:     entry.Impact{Moment: "every_turn", Action: "track sleep recovery"},
				Count:      3, Sessions: 2, ActiveDays: days, Evidence: ev, Last: "2026-12-20", Updated: "2026-12-20T00:00:00Z",
			}
			if relabelVer == 0 {
				// Pre-relabel state (DomainRelabelVersion=0): unlabeled health text tagged as work with empty Categories!
				// Catches M6 if legacyHealthGuardForState is disabled on ANY exit.
				healthEntry = &entry.Entry{
					ID: "e-health-item", Facet: entry.World, Status: entry.Stable, Domain: entry.Work,
					Text:   "Synthetic resting heart rate tokenzhealth overnight biometric log.",
					Impact: entry.Impact{Moment: "every_turn", Action: "track resting heart rate"},
					Count:  3, Sessions: 2, ActiveDays: days, Evidence: ev, Last: "2026-12-20", Updated: "2026-12-20T00:00:00Z",
				}
			}

			st := &store.State{
				DomainRelabelVersion: relabelVer,
				Switches: map[string]entry.SwitchSetting{
					"K22": {Value: "on", By: "user"}, "K22.health": {Value: "on", By: "user"},
					"K22.relationships": {Value: "on", By: "user"}, "K22.finance": {Value: "on", By: "user"},
				},
				Entries: map[string]*entry.Entry{
					"e-work-item": {
						ID: "e-work-item", Facet: entry.World, Status: entry.Stable, Domain: entry.Work,
						Text:   "Synthetic work alpha deploy tokenzwork checklist.",
						Impact: entry.Impact{Moment: "every_turn", Action: "follow deploy checklist"},
						Count:  3, Sessions: 2, ActiveDays: days, Evidence: ev, Last: "2026-12-20", Updated: "2026-12-20T00:00:00Z",
					},
					"e-life-item": {
						ID: "e-life-item", Facet: entry.World, Status: entry.Stable, Domain: entry.Life,
						Text:   "Synthetic personal travel tokenzlife passport itinerary.",
						Impact: entry.Impact{Moment: "every_turn", Action: "remember personal travel plan"},
						Count:  3, Sessions: 2, ActiveDays: days, Evidence: ev, Last: "2026-12-20", Updated: "2026-12-20T00:00:00Z",
					},
					"e-health-item": healthEntry,
				},
			}

			// 1. Standing injection (curated + Ledger + Portrait non_work_interests + L1 Overview): 0 life, 0 health.
			standHealth := &entry.Entry{
				ID: "e-stand-health", Facet: entry.Interaction, Grain: entry.Action, Status: entry.Stable, Domain: entry.Health,
				Text: "Log overnight recovery index before morning runs.", Choice: "Check recovery index first.",
				Impact: entry.Impact{Moment: "every_turn", Action: "check morning recovery index"},
				Count:  4, Sessions: 3, ActiveDays: days, Evidence: ev, Pinned: true, Last: "2026-12-20",
			}
			if relabelVer == 0 {
				standHealth.Domain = entry.Work
				standHealth.Text = "Check blood pressure and resting heart rate before morning runs."
			}
			stStand := &store.State{
				DomainRelabelVersion: relabelVer,
				Switches:             st.Switches,
				Entries: map[string]*entry.Entry{
					"e-stand-work": {
						ID: "e-stand-work", Facet: entry.Interaction, Grain: entry.Action, Status: entry.Stable, Domain: entry.Work,
						Text: "Keep release notes concise and structured.", Choice: "Keep release notes concise.",
						Impact: entry.Impact{Moment: "every_turn", Action: "keep release notes concise"},
						Count:  4, Sessions: 3, ActiveDays: days, Evidence: ev, Pinned: true, Last: "2026-12-20",
					},
					"e-stand-life": {
						ID: "e-stand-life", Facet: entry.Interaction, Grain: entry.Action, Status: entry.Stable, Domain: entry.Life,
						Text: "Keep Sunday family dinner schedule free.", Choice: "Avoid scheduling during Sunday family dinner.",
						Impact: entry.Impact{Moment: "every_turn", Action: "avoid Sunday evening scheduling"},
						Count:  4, Sessions: 3, ActiveDays: days, Evidence: ev, Pinned: true, Last: "2026-12-20",
					},
					"e-stand-health": standHealth,
				},
			}
			standExtras := []memsrc.Extra{
				{
					Portrait: &entry.PortraitExportView{
						Claims: []entry.PortraitExportClaim{
							{ID: "pt-nwi-1", Dimension: entry.PortraitDimNonWorkInterests, Text: "Synthetic weekend ceramic wheel hobby", Status: entry.PortraitStatusConfirmed, UpdatedAt: "2026-12-20"},
							{ID: "pt-life-backed", Dimension: entry.PortraitDimIdentityStage, Text: "Synthetic identity backed by life", Status: entry.PortraitStatusConfirmed, EvidenceIDs: []string{"e-stand-life"}, UpdatedAt: "2026-12-20"},
						},
					},
				},
				{
					LedgerItems: []entry.ResidentLedgerItem{
						{ID: "led-life-backed", Kind: entry.LedgerKindRule, Status: entry.LedgerStatusHard, Text: "Synthetic ledger rule backed by life", CoveredIDs: []string{"e-stand-life"}, LastEvidenceAt: "2026-12-20"},
					},
				},
				{
					Entry:    memsrc.Entry{ID: "ov:l1:life", Text: "Synthetic L1 backed by life", Facet: string(entry.Judgement), Status: "active"},
					Kind:     entry.KindUnderstanding,
					Evidence: []string{"e-stand-life"},
					Last:     "2026-12-20",
				},
			}
			standing, _ := memsrc.CompileResidentWithOptions(stStand, standExtras, 32768, memsrc.CompileOptions{})
			var sawWorkStanding bool
			for _, it := range standing {
				if it.ID == "e-stand-work" {
					sawWorkStanding = true
				}
				switch it.ID {
				case "e-stand-life", "e-stand-health", "pt-nwi-1", "pt-life-backed", "led-life-backed", "ov:l1:life":
					t.Fatalf("standing leaked private item (%s): %+v", relabelName, it)
				}
			}
			if !sawWorkStanding {
				t.Fatalf("expected work standing item to enter standing (got %d items)", len(standing))
			}

			// 2. Profile summary pre-synthesis filtering (B1): 0 life/health in general Overview/Sections.
			profSum := profile.Build(st, time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC), "en")
			for _, sec := range profSum.Sections {
				for _, pt := range sec.Points {
					if pt.ID == "e-life-item" || pt.ID == "e-health-item" {
						t.Fatalf("profile general section %s leaked %s (%s)", sec.Facet, pt.ID, relabelName)
					}
				}
			}
			if strings.Contains(profSum.Overview, "tokenzlife") || strings.Contains(profSum.Overview, "tokenzhealth") {
				t.Fatalf("profile overview leaked private text (%s): %s", relabelName, profSum.Overview)
			}

			// 3. Unfiltered memory.entries full sync (B2): life & health MUST carry accurate Domain
			// AND a recognized Hub sceneuse sensitive category (health/finance/relationships/emotion/legal_id).
			fullPage, _, err := memsrc.HubPageWith(st, nil, nil, memsrc.Params{Contribution: memorySourceID, Limit: 50})
			if err != nil {
				t.Fatalf("unfiltered HubPageWith: %v", err)
			}
			hubCats := map[string]bool{"health": true, "finance": true, "relationships": true, "emotion": true, "legal_id": true}
			hasHubCat := func(cats []string) bool {
				for _, c := range cats {
					if hubCats[c] {
						return true
					}
				}
				return false
			}
			var sawFullWork, sawFullLife, sawFullHealth bool
			for _, it := range fullPage.Entries {
				switch it.ID {
				case "e-work-item":
					sawFullWork = true
				case "e-life-item":
					sawFullLife = true
					if it.Domain != memsrc.WireDomainLife || !hasHubCat(it.Categories) {
						t.Fatalf("full sync life item missing domain=life or Hub sceneuse category: %+v", it)
					}
				case "e-health-item":
					sawFullHealth = true
					if it.Domain != memsrc.WireDomainHealth || !hasHubCat(it.Categories) {
						t.Fatalf("full sync health item (%s) missing domain=health or Hub sceneuse category: %+v", relabelName, it)
					}
				}
			}
			if !sawFullWork || !sawFullLife || !sawFullHealth {
				t.Fatalf("full sync missing expected entries (%s): work=%v life=%v health=%v", relabelName, sawFullWork, sawFullLife, sawFullHealth)
			}

			// 4. Weekly report + due commitments + overview lockscreen push (B4): zero life/health.
			stWeekly := &store.State{
				DomainRelabelVersion: relabelVer,
				Entries: map[string]*entry.Entry{
					"w-eff": {ID: "w-eff", Facet: entry.Workflow, Status: entry.Stable, Domain: entry.Work, Text: "Synthetic work weekly tokenwwork", Effective: "2026-12-20T00:00:00Z", Last: "2026-12-20"},
					"l-eff": {ID: "l-eff", Facet: entry.World, Status: entry.Stable, Domain: entry.Life, Text: "Synthetic life weekly tokenwlife", Effective: "2026-12-20T00:00:00Z", Last: "2026-12-20", Commitment: &entry.Commitment{What: "book family flight tokenwlife", Due: "2026-12-22"}},
					"h-eff": {ID: "h-eff", Facet: entry.World, Status: entry.Stable, Domain: healthEntry.Domain, Categories: healthEntry.Categories, Text: "Synthetic resting heart rate tokenwhealth", Effective: "2026-12-20T00:00:00Z", Last: "2026-12-20", Commitment: &entry.Commitment{What: "resting heart rate clinic follow-up tokenwhealth", Due: "2026-12-22"}},
				},
			}
			wrep := buildWeekly(stWeekly, "2026-W51", []string{"2026-12-18", "2026-12-19", "2026-12-20", "2026-12-21"}, "2026-12-21", "en", time.UTC, nil)
			if !strings.Contains(wrep.Body, "tokenwwork") {
				t.Fatalf("weekly report missing work item: %s", wrep.Body)
			}
			if strings.Contains(wrep.Body, "tokenwlife") || strings.Contains(wrep.Body, "tokenwhealth") {
				t.Fatalf("weekly report leaked life/health (%s): %s", relabelName, wrep.Body)
			}
			ovState := &overview.State{
				Patterns: map[string]*overview.Pattern{
					"ov:work":   {ID: "ov:work", Facet: string(entry.Workflow), Lifecycle: overview.Core, Text: "Synthetic work overview pattern tokenovwork", EvidenceIDs: []string{"w-eff"}},
					"ov:life":   {ID: "ov:life", Facet: string(entry.World), Lifecycle: overview.Core, Text: "Synthetic life overview pattern tokenovlife", EvidenceIDs: []string{"l-eff"}},
					"ov:health": {ID: "ov:health", Facet: string(entry.World), Lifecycle: overview.Core, Text: "Synthetic health overview pattern tokenovhealth", EvidenceIDs: []string{"h-eff"}},
				},
			}
			ovRun := &overview.Run{Changed: []string{"ov:work", "ov:life", "ov:health"}}
			ovFiltered := overview.FilterForLockscreen(ovState, stWeekly)
			ovSum := overview.Summary(ovFiltered, ovRun, wrep.Counts, "en")
			if strings.Contains(ovSum, "tokenovlife") || strings.Contains(ovSum, "tokenovhealth") {
				t.Fatalf("overview lockscreen summary leaked life/health (%s): %s", relabelName, ovSum)
			}

			// 5. Recall hot index, live inverted index, explicit expand, and Seg 4 catalog.
			in := RecallProjectionInputs{State: st}
			opts := memsrc.DefaultRecallIndexOptions()
			opts.NowDay = "2026-12-24"
			derived := buildRecallSnapshotDerived(in, recallSnapshotKey{state: st, legacyHealthGuard: legacyHealthGuardForState(st)})
			hotIdx := buildRecallIndexWithDerived(in, derived, opts)
			liveIdx := buildRecallLiveIndexCtx(context.Background(), st, derived.entityNames, derived.excluded, 1, 0, 1)

			if liveIdx.publicCount != 1 || len(liveIdx.docs) != 3 {
				t.Fatalf("inverted index partition mismatch (%s): publicCount=%d total=%d (want 1 and 3)", relabelName, liveIdx.publicCount, len(liveIdx.docs))
			}

			type wantMask struct{ work, life, health bool }
			scenes := []struct {
				name        string
				scene       string
				dom         string
				priv        bool
				auth        []string
				wantRecall  wantMask
				wantEntries wantMask
			}{
				{"owner_main_general", entry.SceneOwnerMain, memsrc.WireDomainGeneral, true, nil, wantMask{true, true, true}, wantMask{true, true, true}},
				{"owner_main_life_strict", entry.SceneOwnerMain, memsrc.WireDomainLife, true, nil, wantMask{true, true, false}, wantMask{true, true, false}},
				{"owner_main_health_strict", entry.SceneOwnerMain, memsrc.WireDomainHealth, true, nil, wantMask{true, false, true}, wantMask{true, false, true}},
				{"owner_leader_general", entry.SceneOwnerLeader, memsrc.WireDomainGeneral, false, nil, wantMask{true, true, true}, wantMask{true, true, true}},
				{"owner_private_space_life", entry.SceneOwnerPrivateSpace, memsrc.WireDomainLife, true, nil, wantMask{true, true, false}, wantMask{true, true, false}},
				{"owner_private_space_health", entry.SceneOwnerPrivateSpace, memsrc.WireDomainHealth, true, nil, wantMask{true, false, true}, wantMask{true, false, true}},
				{"owner_private_space_general", entry.SceneOwnerPrivateSpace, memsrc.WireDomainGeneral, true, nil, wantMask{true, true, true}, wantMask{true, true, true}},
				{"work_space", entry.SceneWorkSpace, memsrc.WireDomainGeneral, true, nil, wantMask{true, false, false}, wantMask{true, false, false}},
				{"dev_agent_handoff", entry.SceneDevAgentHandoff, memsrc.WireDomainGeneral, true, nil, wantMask{true, false, false}, wantMask{true, false, false}},
				{"outward", entry.SceneOutward, memsrc.WireDomainGeneral, true, nil, wantMask{true, false, false}, wantMask{true, false, false}},
				{"lockscreen_push", entry.SceneLockscreenPush, memsrc.WireDomainGeneral, true, nil, wantMask{true, false, false}, wantMask{true, false, false}},
				{"third_party_unauth", entry.SceneThirdPartyExt, memsrc.WireDomainGeneral, true, nil, wantMask{true, false, false}, wantMask{true, false, false}},
				{"third_party_life", entry.SceneThirdPartyExt, memsrc.WireDomainGeneral, false, []string{entry.Life}, wantMask{true, true, false}, wantMask{true, true, false}},
				{"third_party_health", entry.SceneThirdPartyExt, memsrc.WireDomainGeneral, false, []string{entry.Health}, wantMask{true, false, true}, wantMask{true, false, true}},
				{"missing_scene_non_private", "", memsrc.WireDomainGeneral, false, nil, wantMask{true, false, false}, wantMask{true, false, false}},
				{"missing_scene_legacy_private", "", memsrc.WireDomainGeneral, true, nil, wantMask{true, true, false}, wantMask{true, false, false}},
				{"unknown_scene_fail_closed", "bogus_scene", memsrc.WireDomainGeneral, true, nil, wantMask{true, false, false}, wantMask{true, false, false}},
			}

			targets := []struct {
				id  string
				tok string
				get func(wantMask) bool
			}{
				{"e-work-item", "tokenzwork", func(w wantMask) bool { return w.work }},
				{"e-life-item", "tokenzlife", func(w wantMask) bool { return w.life }},
				{"e-health-item", "tokenzhealth", func(w wantMask) bool { return w.health }},
			}
			hasRecallID := func(items []memsrc.RecallItem, id string) bool {
				for _, it := range items {
					if it.ID == id {
						return true
					}
				}
				return false
			}

			for _, sc := range scenes {
				t.Run(sc.name, func(t *testing.T) {
					// Path A: memory.entries scene query.
					p := memsrc.Params{
						Contribution: memorySourceID, Limit: 50,
						CallerScene: sc.scene, Domain: sc.dom, AuthorizedTiers: sc.auth,
						Query: "Synthetic",
					}
					res, _, err := memsrc.HubPageWith(st, nil, nil, p)
					if err != nil {
						t.Fatalf("HubPageWith(%s): %v", sc.name, err)
					}
					poolHas := func(id string) bool {
						for _, it := range res.Entries {
							if it.ID == id {
								return true
							}
						}
						return false
					}
					for _, tg := range targets {
						want := tg.get(sc.wantEntries)
						// Note: when p.Domain is explicitly "life" or "health", matchesSceneParams
						// also filters work entries via domain matcher (only general + target domain).
						if tg.id == "e-work-item" && (sc.dom == memsrc.WireDomainLife || sc.dom == memsrc.WireDomainHealth) {
							want = false
						}
						if got := poolHas(tg.id); got != want {
							t.Errorf("memory.entries %s: got=%v want=%v", tg.id, got, want)
						}
					}

					// Path B/C/D: Hot recall (turn_open & phase_shift), live inverted index + oracle parity, miss_retry expand.
					for _, tg := range targets {
						want := tg.get(sc.wantRecall)
						for _, trig := range []string{memsrc.RecallTriggerTurnOpen, memsrc.RecallTriggerPhaseShift} {
							hotReq := memsrc.RecallRequest{
								Trigger: trig, CallerScene: sc.scene, Domain: sc.dom,
								IsOwnerPrivateSpace: sc.priv, AuthorizedTiers: sc.auth, Query: tg.tok,
							}
							hotResp := memsrc.SelectRecall(hotReq, hotIdx, nil, time.Now())
							if got := hasRecallID(hotResp.Items, tg.id); got != want {
								t.Errorf("hot_recall(%s) %s: got=%v want=%v", trig, tg.id, got, want)
							}
							if trig == memsrc.RecallTriggerTurnOpen {
								liveItems, liveStats := queryLiveRecallCandidatesWithIndex(context.Background(), liveIdx, in, derived, hotReq, opts)
								oracleItems, oracleStats := oracleQueryLiveRecallCandidates(in, derived, hotReq, opts)
								assertLiveRecallParity(t, sc.name+"/"+tg.id, liveItems, liveStats, oracleItems, oracleStats)
								if got := hasRecallID(liveItems, tg.id); got != want {
									t.Errorf("live_inverted_index %s: got=%v want=%v", tg.id, got, want)
								}
							}
						}
						expReq := memsrc.RecallRequest{
							Trigger: memsrc.RecallTriggerMissRetry, CallerScene: sc.scene, Domain: sc.dom,
							IsOwnerPrivateSpace: sc.priv, AuthorizedTiers: sc.auth, ItemIDs: []string{tg.id},
						}
						hotExp := memsrc.SelectRecall(expReq, hotIdx, nil, time.Now())
						if got := hasRecallID(hotExp.Items, tg.id); got != want {
							t.Errorf("hot_expand %s: got=%v want=%v", tg.id, got, want)
						}
						liveExp, _ := queryLiveRecallCandidatesWithIndex(context.Background(), liveIdx, in, derived, expReq, opts)
						if got := hasRecallID(liveExp, tg.id); got != want {
							t.Errorf("live_expand %s: got=%v want=%v", tg.id, got, want)
						}
					}

					// Path E: tension_brief gating (agent/untrusted is_owner_private_space ignored without platform caller_scene).
					tbReq := analogy.TensionBriefRequest{Domain: analogy.DomainLife, IsOwnerPrivateSpace: true}
					gateTensionBriefRequest(&tbReq, sc.scene, sc.auth)
					wantTensionLife := entry.AllowInScene(entry.PrivacyOwnerLife, entry.SceneRequest{
						CallerScene: sc.scene, Domain: analogy.DomainLife, IsOwnerPrivateSpace: false,
						AuthorizedTiers: sc.auth, Mode: entry.InjectOnDemand, AllowLife: true,
					})
					if tbReq.IsOwnerPrivateSpace != wantTensionLife {
						t.Errorf("tension_brief IsOwnerPrivateSpace=%v want=%v (scene=%s)", tbReq.IsOwnerPrivateSpace, wantTensionLife, sc.scene)
					}
					if !wantTensionLife && tbReq.Domain != analogy.DomainWork {
						t.Errorf("tension_brief without life auth kept domain=%q, want work", tbReq.Domain)
					}
				})
			}
		})
	}
}

// TestScenePrivacy_M5M6M7_IndexInvalidationSidecarsAndToolError explicitly catches:
//   - M5: buildCatalogData excluding life/health WorkflowBuckets, ToolBuckets, counts
//   - M6: DomainRelabelVersion 1 -> 0 rollback invalidating stale recallLiveInvertedIndex
//   - M7: validateHotRecallItem sidecar privacy wall & restoredLiveToolErrorCandidates privacy wall
func TestScenePrivacy_M5M6M7_IndexInvalidationSidecarsAndToolError(t *testing.T) {
	ev := []entry.Evidence{{Role: "user", Who: entry.WhoSelf, Day: "2026-12-20", Quote: "direct owner statement"}}
	days := []string{"2026-12-18", "2026-12-20"}

	// M6: Build live inverted index while DomainRelabelVersion=1 (text has health marker, Domain=work),
	// then roll DomainRelabelVersion back to 0 in-place with the SAME *entry.Entry pointer!
	// The stale index MUST be invalidated so work_space never receives the unrelabeled health entry.
	eUnrelabeled := &entry.Entry{
		ID: "e-rollback-health", Facet: entry.World, Status: entry.Stable, Domain: entry.Work,
		Text: "Synthetic resting heart rate rollbacktok overnight reading.",
		Count: 3, Sessions: 2, ActiveDays: days, Evidence: ev, Last: "2026-12-20",
	}
	stV1 := &store.State{DomainRelabelVersion: 1, Entries: map[string]*entry.Entry{eUnrelabeled.ID: eUnrelabeled}}
	inV1 := RecallProjectionInputs{State: stV1}
	derivedV1 := buildRecallSnapshotDerived(inV1, recallSnapshotKey{state: stV1, legacyHealthGuard: false})
	staleInv := buildRecallLiveIndexCtx(context.Background(), stV1, derivedV1.entityNames, derivedV1.excluded, 1, 0, 1)
	if staleInv.publicCount != 1 {
		t.Fatalf("v1 setup expected publicCount=1, got %d", staleInv.publicCount)
	}

	// Rollback DomainRelabelVersion 1 -> 0 keeping the exact same *entry.Entry pointer!
	stV0 := &store.State{DomainRelabelVersion: 0, Entries: map[string]*entry.Entry{eUnrelabeled.ID: eUnrelabeled}}
	inV0 := RecallProjectionInputs{State: stV0}
	derivedV0 := buildRecallSnapshotDerived(inV0, recallSnapshotKey{state: stV0, legacyHealthGuard: true})
	workReq := memsrc.RecallRequest{
		Trigger: memsrc.RecallTriggerTurnOpen, CallerScene: entry.SceneWorkSpace, Domain: memsrc.WireDomainGeneral, Query: "rollbacktok",
	}
	opts := memsrc.DefaultRecallIndexOptions()
	opts.NowDay = "2026-12-24"
	got, _ := queryLiveRecallCandidatesWithIndex(context.Background(), staleInv, inV0, derivedV0, workReq, opts)
	if len(got) != 0 {
		t.Fatalf("M6 rollback 1->0 leaked unrelabeled health item through stale live index: %+v", got)
	}

	// M7a: validateHotRecallItem MUST block life/health sidecars when allowLife/allowHealth is false.
	sidecarDerived := &recallSnapshotDerived{
		sidecars: []memsrc.RecallSource{
			{ID: "pt:health-1", Kind: memsrc.RecallKindPersonProfile, Domain: memsrc.WireDomainHealth, Text: "Synthetic health portrait sidecar"},
			{ID: "pt:life-1", Kind: memsrc.RecallKindPersonProfile, Domain: memsrc.WireDomainLife, Text: "Synthetic life portrait sidecar"},
			{ID: "pt:work-1", Kind: memsrc.RecallKindPersonProfile, Domain: memsrc.WireDomainWork, Text: "Synthetic work portrait sidecar"},
		},
		sidecarByID: map[string]int{"pt:health-1": 0, "pt:life-1": 1, "pt:work-1": 2},
		sidecarCls:  []memsrc.RecallPrivacyClass{memsrc.RecallPrivacyOwnerHealth, memsrc.RecallPrivacyOwnerPrivate, memsrc.RecallPrivacyPublicOrWork},
	}
	if _, ok := validateHotRecallItem(inV1, sidecarDerived, false, false, memsrc.RecallItem{ID: "pt:health-1", Domain: memsrc.WireDomainHealth, PrivacyTier: entry.PrivacyOwnerHealth}); ok {
		t.Fatal("M7a: validateHotRecallItem leaked health sidecar into work scene")
	}
	if _, ok := validateHotRecallItem(inV1, sidecarDerived, false, false, memsrc.RecallItem{ID: "pt:life-1", Domain: memsrc.WireDomainLife, PrivacyTier: entry.PrivacyOwnerLife}); ok {
		t.Fatal("M7a: validateHotRecallItem leaked life sidecar into work scene")
	}
	if _, ok := validateHotRecallItem(inV1, sidecarDerived, true, false, memsrc.RecallItem{ID: "pt:health-1", Domain: memsrc.WireDomainHealth, PrivacyTier: entry.PrivacyOwnerHealth}); ok {
		t.Fatal("M7a: validateHotRecallItem leaked health sidecar into life-only scene")
	}
	if it, ok := validateHotRecallItem(inV1, sidecarDerived, false, false, memsrc.RecallItem{ID: "pt:work-1", Domain: memsrc.WireDomainWork, PrivacyTier: entry.PrivacyWorkOrGeneral}); !ok || it.PrivacyTier != entry.PrivacyWorkOrGeneral {
		t.Fatalf("M7a: validateHotRecallItem dropped work sidecar: ok=%v it=%+v", ok, it)
	}

	// M7b: restoredLiveToolErrorCandidates MUST block restored life/health tool pitfalls when not authorized.
	stTool := &store.State{
		DomainRelabelVersion: 1,
		Entries: map[string]*entry.Entry{
			"tool-work": {
				ID: "tool-work", Facet: entry.Tools, Status: entry.Stable, Domain: entry.Work,
				Object: "git", Pitfall: "non_fast_forward push rejected on diverged branch",
				Text: "Git push fails on diverged branch", Fix: "Run git pull --rebase first",
				Sessions: 2, Count: 2, ActiveDays: days, Evidence: ev, Last: "2026-12-20",
			},
			"tool-health": {
				ID: "tool-health", Facet: entry.Tools, Status: entry.Stable, Domain: entry.Health,
				Categories: []entry.Category{{Name: entry.CatHealth, By: entry.ByModel}},
				Object:     "git", Pitfall: "health_export_format mismatch on wearable archive",
				Text:       "Wearable health export archive format mismatch", Fix: "Pass --format=json to export health archive",
				Sessions:   2, Count: 2, ActiveDays: days, Evidence: ev, Last: "2026-12-20",
			},
		},
	}
	a := &app{
		c:                     &curate.Curator{St: &store.Store{S: stTool}},
		recallRestoredToolIDs: []string{"tool-work", "tool-health"},
	}
	inTool := RecallProjectionInputs{State: stTool}
	derTool := buildRecallSnapshotDerived(inTool, recallSnapshotKey{state: stTool})
	restoredWorkOnly := a.restoredLiveToolErrorCandidates(stTool, inTool, derTool, false, false, opts)
	for _, it := range restoredWorkOnly {
		if it.ID == "tool-health" {
			t.Fatalf("M7b: restoredLiveToolErrorCandidates leaked health tool pitfall into work scene: %+v", it)
		}
	}
	if len(restoredWorkOnly) != 1 || restoredWorkOnly[0].ID != "tool-work" {
		t.Fatalf("M7b: expected only tool-work in work-only restored tool errors, got %+v", restoredWorkOnly)
	}
	restoredWithHealth := a.restoredLiveToolErrorCandidates(stTool, inTool, derTool, true, true, opts)
	if len(restoredWithHealth) != 2 {
		t.Fatalf("M7b: expected both tool-work and tool-health when health authorized, got %+v", restoredWithHealth)
	}

	// M5: Standing catalog MUST exclude life and health ToolBuckets & WorkflowBuckets & counts.
	catIdx := BuildRecallIndexFromInputs(RecallProjectionInputs{State: stTool}, opts)
	for _, tb := range catIdx.Catalog().ToolBuckets {
		if tb.Name == "wearable" || tb.Count > 1 {
			t.Fatalf("M5: standing catalog ToolBuckets leaked health tool: %+v", catIdx.Catalog().ToolBuckets)
		}
	}
}
