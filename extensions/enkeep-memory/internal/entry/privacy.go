package entry

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"sort"
	"strings"
)

const (
	General = "general"
	Health  = "health"
)

// PrivacyTier is the closed privacy tier computed once at store/derivation boundaries.
// Zero value (PrivacyUnset) always fails closed.
type PrivacyTier string

const (
	PrivacyUnset         PrivacyTier = ""
	PrivacyWorkOrGeneral PrivacyTier = "work_or_general"
	PrivacyOwnerLife     PrivacyTier = "owner_life"
	PrivacyOwnerHealth   PrivacyTier = "owner_health"
)

func (t PrivacyTier) rank() int {
	switch t {
	case PrivacyWorkOrGeneral:
		return 1
	case PrivacyOwnerLife:
		return 2
	case PrivacyOwnerHealth:
		return 3
	}
	return 0
}

func (t PrivacyTier) Valid() bool { return t.rank() > 0 }
func MaxPrivacyTier(a, b PrivacyTier) PrivacyTier {
	if a.rank() >= b.rank() {
		return a
	}
	return b
}

// PrivacyLookup resolves an ID to its precomputed tier; ok=false means missing, deleted, or wrong.
type PrivacyLookup func(id string) (tier PrivacyTier, ok bool)

const (
	SceneOwnerMain         = "owner_main"
	SceneOwnerLeader       = "owner_leader"
	SceneOwnerPrivateSpace = "owner_private_space"
	SceneWorkSpace         = "work_space"
	SceneDevAgentHandoff   = "dev_agent_handoff"
	SceneOutward           = "outward"
	SceneLockscreenPush    = "lockscreen_push"
	SceneThirdPartyExt     = "third_party_ext"
)

type InjectMode uint8

const (
	InjectOnDemand InjectMode = iota
	InjectStanding
)

type SceneRequest struct {
	CallerScene, Space, Domain string
	AuthorizedTiers            []string
	Mode                       InjectMode
}

// AllowInScene is the single exit predicate. Non-health same-space readback is allowed
// on demand in SceneWorkSpace when originSpace matches req.Space.
func AllowInScene(tier PrivacyTier, originSpace string, req SceneRequest) bool {
	if !tier.Valid() {
		return false
	}
	scene := strings.ToLower(strings.TrimSpace(req.CallerScene))
	if req.Mode == InjectStanding {
		return scene != SceneThirdPartyExt && tier == PrivacyWorkOrGeneral
	}
	if tier == PrivacyWorkOrGeneral {
		return true
	}
	switch scene {
	case SceneOwnerMain, SceneOwnerLeader:
		return true
	case SceneOwnerPrivateSpace:
		return tier == PrivacyOwnerLife || strings.EqualFold(strings.TrimSpace(req.Domain), Health) || strings.EqualFold(strings.TrimSpace(req.Space), Health)
	case SceneWorkSpace:
		return tier == PrivacyOwnerLife && req.Space != "" && originSpace != "" && strings.EqualFold(strings.TrimSpace(req.Space), strings.TrimSpace(originSpace))
	case SceneThirdPartyExt:
		want := Life
		if tier == PrivacyOwnerHealth {
			want = Health
		}
		return slices.ContainsFunc(req.AuthorizedTiers, func(s string) bool { return strings.EqualFold(strings.TrimSpace(s), want) })
	}
	return false
}

func NormalizeSpaceDomain(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case Work, "workspace":
		return Work
	case Life, "personal":
		return Life
	case Health:
		return Health
	}
	return ""
}

func SpaceDomainsFingerprint(domains map[string]string) string {
	var pairs []string
	for k, v := range domains {
		if sp, dom := strings.ToLower(strings.TrimSpace(k)), NormalizeSpaceDomain(v); sp != "" && dom != "" {
			pairs = append(pairs, sp+"="+dom)
		}
	}
	if len(pairs) == 0 {
		return ""
	}
	sort.Strings(pairs)
	h := sha256.Sum256([]byte(strings.Join(pairs, "\n")))
	return hex.EncodeToString(h[:8])
}

// ExplicitSpaceDomainTier maps an origin space to its monotonic privacy elevation.
// Built-in "health" yields health; explicit "work" or unset "" never downgrades content.
func ExplicitSpaceDomainTier(space string, explicit map[string]string) PrivacyTier {
	sp := strings.ToLower(strings.TrimSpace(space))
	if sp == Health || NormalizeSpaceDomain(explicit[sp]) == Health {
		return PrivacyOwnerHealth
	}
	if NormalizeSpaceDomain(explicit[sp]) == Life {
		return PrivacyOwnerLife
	}
	return PrivacyUnset
}

var (
	healthTags         = strings.Fields("health medical clinical medical_clinic symptom diagnos health_lifestyle 健康 医疗")                                                                                                                                                                                                                                                  // i18n-ignore
	lifeCats           = strings.Fields("finance relationships relationship emotion legal_id legal family personal life spouse wife husband parent child sibling brother sister relative friend alumni family_of spouse_of wife_of husband_of parent_of child_of sibling_of brother_of sister_of relative_of friend_of alumni_of personal_of 财务 金融 关系 情感 情绪 证件 家庭 生活 私人") // i18n-ignore
	healthASCIIMarkers = []string{"apple health", "blood pressure", "heart rate", "resting heart", "blood oxygen", "medication", "prescription", "clinic visit", "medical record", "sleep stage", "biometric", "diagnosis"}
	healthCJKMarkers   = strings.Fields("心率 血氧 血压 医疗 医院 吃药 睡眠分期 慢性病") // i18n-ignore
	healthReplacer     = strings.NewReplacer("-", " ", "_", " ")
)

func MatchesLegacyHealthText(hay string) bool {
	if len(hay) < 6 {
		return false
	}
	if slices.ContainsFunc(healthCJKMarkers, func(kw string) bool { return strings.Contains(hay, kw) }) {
		return true
	}
	low := healthReplacer.Replace(strings.ToLower(hay))
	return slices.ContainsFunc(healthASCIIMarkers, func(kw string) bool { return strings.Contains(low, kw) })
}

func IsHealthTag(s string) bool {
	return slices.Contains(healthTags, strings.ToLower(strings.TrimSpace(s)))
}
func IsKnownPublicDomain(raw string) bool {
	d := strings.ToLower(strings.TrimSpace(raw))
	return d == "" || d == Work || d == General || d == "workspace"
}
func BaseEntryID(raw string) string {
	s, _, _ := strings.Cut(strings.TrimSpace(raw), "@")
	return strings.TrimSpace(s)
}
func IsUnknownBackingEntry(e *Entry) bool {
	return e == nil || e.Deleted || (len(e.Verdicts) > 0 && e.Verdicts[len(e.Verdicts)-1].Mark == "wrong")
}

// ClassifyOwnMeta computes an item's own (non-graph) tier and reason; health is strict across all facets.
func ClassifyOwnMeta(dom, dim, originSpace string, cats []string, explicit map[string]string, guardrailExempt bool, relabelVer int, texts ...string) (PrivacyTier, string) {
	tier, reason := PrivacyWorkOrGeneral, "work"
	switch d := strings.ToLower(strings.TrimSpace(dim)); d {
	case PortraitDimHealthLifestyle:
		return PrivacyOwnerHealth, "portrait_dim:health"
	case PortraitDimNonWorkInterests, PortraitDimEmotionStress, PortraitDimRelationshipsFamily, PortraitDimFinanceLegal:
		tier, reason = PrivacyOwnerLife, "portrait_dim:"+d
	}
	if d := strings.ToLower(strings.TrimSpace(dom)); !IsKnownPublicDomain(d) {
		if IsHealthTag(d) {
			return PrivacyOwnerHealth, "domain:health"
		}
		if tier == PrivacyWorkOrGeneral {
			tier, reason = PrivacyOwnerLife, "domain:"+d
		}
	}
	for _, raw := range cats {
		if c := strings.ToLower(strings.TrimSpace(raw)); IsHealthTag(c) {
			return PrivacyOwnerHealth, "cat:health"
		} else if c != "" && (CategoryOf(c) != "" || slices.Contains(lifeCats, c)) && tier == PrivacyWorkOrGeneral {
			tier, reason = PrivacyOwnerLife, "cat:"+c
		}
	}
	if st := ExplicitSpaceDomainTier(originSpace, explicit); st == PrivacyOwnerHealth {
		return PrivacyOwnerHealth, "space_domain:health"
	} else if st == PrivacyOwnerLife && tier == PrivacyWorkOrGeneral {
		tier, reason = PrivacyOwnerLife, "space_domain:life"
	}
	if relabelVer < 1 && !guardrailExempt && slices.ContainsFunc(texts, MatchesLegacyHealthText) {
		return PrivacyOwnerHealth, "legacy_health_text"
	}
	return tier, reason
}

func ClassifyEntryOwn(e *Entry, relabelVer int, explicit map[string]string) (PrivacyTier, string) {
	if e == nil {
		return PrivacyUnset, "nil_entry"
	}
	exempt := IsGuardrailExempt(e) && CanExemptGuardrail(e)
	var cats []string
	addCat := func(raw string) {
		if canon := CategoryOf(raw); canon != "" {
			raw = canon
		} else {
			raw = strings.TrimSpace(raw)
		}
		if raw != "" && !slices.Contains(e.CatsRemoved, raw) && !slices.Contains(cats, raw) {
			cats = append(cats, raw)
		}
	}
	for _, c := range e.Categories {
		if !exempt || c.By == ByUser {
			addCat(c.Name)
		}
	}
	if !exempt {
		addCat(e.Sensitive)
	}
	return ClassifyOwnMeta(e.Domain, "", e.OriginSpace, cats, explicit, exempt, relabelVer,
		e.Text, e.Situation, e.Choice, e.Why, e.Object, e.Pitfall, e.Fix)
}

type DerivedMode uint8

const (
	DerivedStrict DerivedMode = iota
	DerivedWorkMethod
	DerivedRuleAuto
	DerivedRuleUserOwned
)

// ResolveDerivedTier resolves a derived item's tier from own metadata and backing IDs.
func ResolveDerivedTier(own PrivacyTier, ownReason string, mode DerivedMode, ids []string, skipA, skipB string, lookup, ruleLookup PrivacyLookup) (PrivacyTier, string, bool) {
	if !own.Valid() {
		own, ownReason = PrivacyWorkOrGeneral, "work"
	}
	if own == PrivacyOwnerHealth {
		return own, ownReason, false
	}
	resolvedRule := false
	if skipB != "" && ruleLookup != nil {
		if rt, ok := ruleLookup(skipB); ok && rt.Valid() {
			resolvedRule = true
			if rt.rank() > own.rank() {
				own, ownReason = rt, "ledger_ref:"+string(rt)
			}
			if own == PrivacyOwnerHealth {
				return own, ownReason, false
			}
		}
	}
	var usable int
	var hasWork, hasLife, hasHealth, hasUnknown bool
	for _, raw := range ids {
		id := BaseEntryID(raw)
		if id == "" || strings.HasPrefix(id, "syn:") || id == skipA || id == skipB {
			continue
		}
		usable++
		if lookup == nil {
			hasUnknown = true
			continue
		}
		switch t, ok := lookup(id); {
		case !ok || !t.Valid():
			hasUnknown = true
		case t == PrivacyOwnerHealth:
			hasHealth = true
		case t == PrivacyOwnerLife:
			hasLife = true
		default:
			hasWork = true
		}
	}
	switch {
	case hasHealth:
		return PrivacyOwnerHealth, "backing:health", false
	case usable == 0 && (resolvedRule || mode == DerivedRuleUserOwned):
		return own, ownReason, false
	case usable == 0:
		return MaxPrivacyTier(own, PrivacyOwnerLife), "unbacked", false
	case (mode == DerivedRuleAuto || mode == DerivedRuleUserOwned) && hasWork:
		if own == PrivacyWorkOrGeneral && hasLife {
			return PrivacyWorkOrGeneral, "rule_mixed_work_life", false
		}
		return own, ownReason, false
	case hasUnknown:
		return MaxPrivacyTier(own, PrivacyOwnerLife), "backing:unknown", false
	case hasLife && mode == DerivedWorkMethod && hasWork && own == PrivacyWorkOrGeneral:
		return PrivacyWorkOrGeneral, "work_method_mixed_work_life", true
	case hasLife:
		return MaxPrivacyTier(own, PrivacyOwnerLife), "backing:life", false
	}
	return own, ownReason, false
}

// ClassifyPersonExportTiers computes FactPrivacyTier and PrivatePrivacyTier independently.
// Private person evaluations (person:portrait:*) never drop below owner_life.
func ClassifyPersonExportTiers(factIDs, privateIDs []string, lookup PrivacyLookup) (factTier, privateTier PrivacyTier) {
	agg := func(base PrivacyTier, ids []string) PrivacyTier {
		if len(ids) == 0 {
			return base
		}
		t, _, _ := ResolveDerivedTier(base, string(base), DerivedStrict, ids, "", "", lookup, nil)
		return t
	}
	return agg(PrivacyWorkOrGeneral, factIDs), agg(PrivacyOwnerLife, privateIDs)
}
