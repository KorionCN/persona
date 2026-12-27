package entry

import "testing"

func TestAllowInScene_FullMatrixAndSameSpaceReadback(t *testing.T) {
	cases := []struct {
		name   string
		tier   PrivacyTier
		origin string
		req    SceneRequest
		want   bool
	}{
		{"unset_always_denied_owner_main", PrivacyUnset, "", SceneRequest{CallerScene: SceneOwnerMain}, false},
		{"unset_always_denied_same_space", PrivacyUnset, "alpha", SceneRequest{CallerScene: SceneWorkSpace, Space: "alpha"}, false},
		{"work_allowed_work_space_ondemand", PrivacyWorkOrGeneral, "", SceneRequest{CallerScene: SceneWorkSpace}, true},
		{"work_allowed_work_space_standing", PrivacyWorkOrGeneral, "", SceneRequest{CallerScene: SceneWorkSpace, Mode: InjectStanding}, true},
		{"life_blocked_other_work_space", PrivacyOwnerLife, "personal-a", SceneRequest{CallerScene: SceneWorkSpace, Space: "work-b"}, false},
		{"life_allowed_same_space_ondemand", PrivacyOwnerLife, "personal-a", SceneRequest{CallerScene: SceneWorkSpace, Space: "personal-a"}, true},
		{"life_blocked_same_space_standing", PrivacyOwnerLife, "personal-a", SceneRequest{CallerScene: SceneWorkSpace, Space: "personal-a", Mode: InjectStanding}, false},
		{"health_blocked_same_space_work_scene", PrivacyOwnerHealth, "personal-a", SceneRequest{CallerScene: SceneWorkSpace, Space: "personal-a"}, false},
		{"life_allowed_owner_main_ondemand", PrivacyOwnerLife, "", SceneRequest{CallerScene: SceneOwnerMain}, true},
		{"health_allowed_owner_main_ondemand", PrivacyOwnerHealth, "", SceneRequest{CallerScene: SceneOwnerMain}, true},
		{"life_blocked_owner_main_standing", PrivacyOwnerLife, "", SceneRequest{CallerScene: SceneOwnerMain, Mode: InjectStanding}, false},
		{"health_blocked_owner_main_standing", PrivacyOwnerHealth, "", SceneRequest{CallerScene: SceneOwnerMain, Mode: InjectStanding}, false},
		{"life_allowed_owner_private_space", PrivacyOwnerLife, "", SceneRequest{CallerScene: SceneOwnerPrivateSpace, Space: "life-space"}, true},
		{"health_blocked_life_private_space", PrivacyOwnerHealth, "", SceneRequest{CallerScene: SceneOwnerPrivateSpace, Space: "life-space", Domain: Life}, false},
		{"health_allowed_health_private_space", PrivacyOwnerHealth, "", SceneRequest{CallerScene: SceneOwnerPrivateSpace, Space: "health", Domain: Health}, true},
		{"life_blocked_outward", PrivacyOwnerLife, "alpha", SceneRequest{CallerScene: SceneOutward, Space: "alpha"}, false},
		{"life_blocked_handoff", PrivacyOwnerLife, "alpha", SceneRequest{CallerScene: SceneDevAgentHandoff, Space: "alpha"}, false},
		{"life_blocked_lockscreen", PrivacyOwnerLife, "alpha", SceneRequest{CallerScene: SceneLockscreenPush, Space: "alpha"}, false},
		{"life_blocked_empty_scene", PrivacyOwnerLife, "alpha", SceneRequest{CallerScene: "", Space: "alpha"}, false},
		{"health_blocked_third_party_life_only", PrivacyOwnerHealth, "", SceneRequest{CallerScene: SceneThirdPartyExt, AuthorizedTiers: []string{"life"}}, false},
		{"life_allowed_third_party_life_only", PrivacyOwnerLife, "", SceneRequest{CallerScene: SceneThirdPartyExt, AuthorizedTiers: []string{"life"}}, true},
		{"health_allowed_third_party_health", PrivacyOwnerHealth, "", SceneRequest{CallerScene: SceneThirdPartyExt, AuthorizedTiers: []string{"health"}}, true},
		{"standing_blocked_third_party", PrivacyWorkOrGeneral, "", SceneRequest{CallerScene: SceneThirdPartyExt, Mode: InjectStanding}, false},
	}
	for _, tc := range cases {
		if got := AllowInScene(tc.tier, tc.origin, tc.req); got != tc.want {
			t.Errorf("%s: AllowInScene(%q, %q, %+v) = %v, want %v", tc.name, tc.tier, tc.origin, tc.req, got, tc.want)
		}
	}
}

func TestClassifyEntryOwn_StrictHealthAcrossToolsAndSpaceMonotonicity(t *testing.T) {
	explicit := map[string]string{"life-space": Life, "work-team": Work}

	// Strict health: even facet=tools with model-tagged health or legacy health text must be health.
	toolsHealthCat := &Entry{
		ID: "t-1", Facet: Tools, Domain: Work,
		Categories: []Category{{Name: CatHealth, By: ByModel}},
		Text:       "sync pipeline retries on timeout",
	}
	if got, _ := ClassifyEntryOwn(toolsHealthCat, 1, explicit); got != PrivacyOwnerHealth {
		t.Fatalf("tools model health category = %q, want %q", got, PrivacyOwnerHealth)
	}
	toolsLegacyHealth := &Entry{
		ID: "t-2", Facet: Tools, Domain: Work,
		Text: "resting heart rate sensor batch fails on rate limit",
	}
	if got, _ := ClassifyEntryOwn(toolsLegacyHealth, 0, explicit); got != PrivacyOwnerHealth {
		t.Fatalf("tools legacy health text (v0) = %q, want %q", got, PrivacyOwnerHealth)
	}
	if got, _ := ClassifyEntryOwn(toolsLegacyHealth, 1, explicit); got != PrivacyWorkOrGeneral {
		t.Fatalf("tools legacy health text after relabel (v1) = %q, want %q", got, PrivacyWorkOrGeneral)
	}

	// L6: domain=life/health with empty categories must never leak as work.
	domLifeOnly := &Entry{ID: "w-l6-1", Facet: World, Domain: Life, Text: "personal errands"}
	if got, _ := ClassifyEntryOwn(domLifeOnly, 1, explicit); got != PrivacyOwnerLife {
		t.Fatalf("L6 domain=life empty cats = %q, want %q", got, PrivacyOwnerLife)
	}
	domHealthOnly := &Entry{ID: "w-l6-2", Facet: World, Domain: Health, Text: "annual checkup"}
	if got, _ := ClassifyEntryOwn(domHealthOnly, 1, explicit); got != PrivacyOwnerHealth {
		t.Fatalf("L6 domain=health empty cats = %q, want %q", got, PrivacyOwnerHealth)
	}

	// Space domain monotonicity: explicit work NEVER overrides content-derived life.
	lifeInExplicitWork := &Entry{ID: "w-sp-1", Facet: World, Domain: Life, OriginSpace: "work-team", Text: "family note"}
	if got, _ := ClassifyEntryOwn(lifeInExplicitWork, 1, explicit); got != PrivacyOwnerLife {
		t.Fatalf("explicit work space must not override domain=life: got %q", got)
	}
	// Explicit life elevates work entry in that space.
	workInExplicitLife := &Entry{ID: "w-sp-2", Facet: World, Domain: Work, OriginSpace: "life-space", Text: "shopping note"}
	if got, _ := ClassifyEntryOwn(workInExplicitLife, 1, explicit); got != PrivacyOwnerLife {
		t.Fatalf("explicit life space must elevate work entry: got %q", got)
	}
	// Built-in health space always yields health even without explicit map.
	inBuiltInHealth := &Entry{ID: "w-sp-3", Facet: World, Domain: Work, OriginSpace: "health", Text: "routine note"}
	if got, _ := ClassifyEntryOwn(inBuiltInHealth, 1, nil); got != PrivacyOwnerHealth {
		t.Fatalf("built-in health space must yield health: got %q", got)
	}
	// Unset custom space name uses NO hardcoded wordlist: content domain governs.
	inUnsetSpaceWork := &Entry{ID: "w-sp-4", Facet: World, Domain: Work, OriginSpace: "personal-custom", Text: "build script"}
	if got, _ := ClassifyEntryOwn(inUnsetSpaceWork, 1, explicit); got != PrivacyWorkOrGeneral {
		t.Fatalf("unset space without explicit domain should not guess from slug: got %q", got)
	}
	inUnsetSpaceLife := &Entry{ID: "w-sp-5", Facet: World, Domain: Life, OriginSpace: "personal-custom", Text: "visa prep"}
	if got, _ := ClassifyEntryOwn(inUnsetSpaceLife, 1, explicit); got != PrivacyOwnerLife {
		t.Fatalf("unset space must keep content-derived life: got %q", got)
	}
}

func TestResolveDerivedTier_L2_L5_O4_O5(t *testing.T) {
	tiers := map[string]PrivacyTier{
		"e-work":   PrivacyWorkOrGeneral,
		"e-life":   PrivacyOwnerLife,
		"e-health": PrivacyOwnerHealth,
	}
	lookup := func(id string) (PrivacyTier, bool) { t, ok := tiers[id]; return t, ok }

	// L2: rule with mixed work+health MUST be health; mixed work+life stays work.
	if got, _, _ := ResolveDerivedTier(PrivacyWorkOrGeneral, "work", DerivedRuleAuto, []string{"e-work", "e-health"}, "", "", lookup, nil); got != PrivacyOwnerHealth {
		t.Fatalf("L2 mixed work+health rule = %q, want %q", got, PrivacyOwnerHealth)
	}
	if got, reason, _ := ResolveDerivedTier(PrivacyWorkOrGeneral, "work", DerivedRuleAuto, []string{"e-work", "e-life"}, "", "", lookup, nil); got != PrivacyWorkOrGeneral || reason != "rule_mixed_work_life" {
		t.Fatalf("L2 mixed work+life rule = (%q, %q), want (work_or_general, rule_mixed_work_life)", got, reason)
	}

	// O4: unbacked user-owned rule falls back to own tier (default work); unbacked auto rule fails closed to life; syn: ignored.
	if got, _, _ := ResolveDerivedTier(PrivacyWorkOrGeneral, "work", DerivedRuleUserOwned, []string{"syn:seed-1"}, "", "", lookup, nil); got != PrivacyWorkOrGeneral {
		t.Fatalf("O4 unbacked user-owned rule = %q, want %q", got, PrivacyWorkOrGeneral)
	}
	if got, _, _ := ResolveDerivedTier(PrivacyOwnerLife, "cat:finance", DerivedRuleUserOwned, nil, "", "", lookup, nil); got != PrivacyOwnerLife {
		t.Fatalf("O4 unbacked user-owned life rule = %q, want %q", got, PrivacyOwnerLife)
	}
	if got, _, _ := ResolveDerivedTier(PrivacyWorkOrGeneral, "work", DerivedRuleAuto, []string{"syn:auto-1"}, "", "", lookup, nil); got != PrivacyOwnerLife {
		t.Fatalf("O4 unbacked auto rule = %q, want %q", got, PrivacyOwnerLife)
	}

	// L5: portrait non_work_interests dimension always classifies as owner_life.
	if got, _ := ClassifyOwnMeta("", PortraitDimNonWorkInterests, "", nil, nil, false, 1, "weekend photography"); got != PrivacyOwnerLife {
		t.Fatalf("L5 non_work_interests = %q, want %q", got, PrivacyOwnerLife)
	}

	// O5: colleague work fact stays work while private evaluation is life/health.
	factTier, privTier := ClassifyPersonExportTiers([]string{"e-work"}, []string{"e-life", "e-health"}, lookup)
	if factTier != PrivacyWorkOrGeneral || privTier != PrivacyOwnerHealth {
		t.Fatalf("O5 person export tiers = (%q, %q), want (work_or_general, owner_health)", factTier, privTier)
	}
}
