package entry

import (
	"math/bits"
	"slices"
	"strings"
)

// PrivacyTier is the closed privacy classification shared across all exits.
// Zero value (PrivacyUnset) is ALWAYS denied by AllowInScene so unclassified outbound items fail closed.
type PrivacyTier uint8

const (
	PrivacyUnset PrivacyTier = iota
	PrivacyWorkOrGeneral
	PrivacyOwnerLife
	PrivacyOwnerHealth
)

// MaxPrivacyTier returns the stricter of two tiers (Health > Life > WorkOrGeneral > Unset).
func MaxPrivacyTier(a, b PrivacyTier) PrivacyTier {
	if a > b {
		return a
	}
	return b
}

// Closed set of canonical platform caller scenes (empty/unrecognized fail closed).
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

// InjectMode distinguishes automatic per-turn standing injection from on-demand recall/reads.
type InjectMode uint8

const (
	InjectOnDemand InjectMode = iota
	InjectStanding
)

// ValidCallerScene reports whether s is one of the 8 canonical caller scenes.
func ValidCallerScene(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case SceneOwnerMain, SceneOwnerLeader, SceneOwnerPrivateSpace,
		SceneWorkSpace, SceneDevAgentHandoff, SceneOutward, SceneLockscreenPush, SceneThirdPartyExt:
		return true
	}
	return false
}

// PrivacyInput holds all inputs to the single ClassifyPrivacy entry point.
type PrivacyInput struct {
	Domain               string
	Categories           []string
	OriginSpaces         []string
	PortraitDim          string
	WorkMethod           bool
	GuardrailExempt      bool
	LegacyHealthFallback bool     // true while State.DomainRelabelVersion < 1
	Texts                []string // evaluated ONLY when LegacyHealthFallback is true
	Entities             []string // evaluated ONLY when LegacyHealthFallback is true
	Sources              []*Entry // backing source entries for synthesized/derived items
}

// SceneRequest carries the caller-side context for AllowInScene.
type SceneRequest struct {
	CallerScene         string
	Domain              string
	IsOwnerPrivateSpace bool
	AuthorizedTiers     []string
	Mode                InjectMode
	AllowLife           bool
}

var (
	healthTagASCII = []string{"health", "medical", "clinical", "symptom", "diagnos"}
	healthTagCJK   = []string{"健康", "医疗"}
	lifeCatASCII   = []string{
		"finance", "relationship", "emotion", "legal_id", "legal", "family", "personal",
		"spouse", "wife", "husband", "parent", "child", "sibling", "brother", "sister",
		"relative", "friend", "alumni",
	}
	lifeSpaceASCII = []string{"life", "personal", "family", "visa", "private"}
	lifeTagCJK     = []string{"财务", "金融", "关系", "情感", "情绪", "证件", "家庭", "生活", "私人"}

	// Pre-relabel transitional health-text guard (unchanged 12 ASCII + 8 CJK markers;
	// consulted ONLY when LegacyHealthFallback is true).
	healthASCIIMarkers = []string{
		"apple health", "blood pressure", "heart rate", "resting heart",
		"blood oxygen", "medication", "prescription", "clinic visit",
		"medical record", "sleep stage", "biometric", "diagnosis",
	}
	healthCJKTextMarkers = []string{
		string([]rune{0x5fc3, 0x7387}), string([]rune{0x8840, 0x6c27}),
		string([]rune{0x8840, 0x538b}), string([]rune{0x533b, 0x7597}),
		string([]rune{0x533b, 0x9662}), string([]rune{0x5403, 0x836f}),
		string([]rune{0x7761, 0x7720, 0x5206, 0x671f}), string([]rune{0x6162, 0x6027, 0x75c5}),
	}
	healthTextFirstByte  [256]uint32
	healthTextSecondByte [256]uint32
)

func init() {
	setASCII := func(tbl *[256]uint32, b byte, bit uint32) {
		tbl[b] |= bit
		if b >= 'a' && b <= 'z' {
			tbl[b-('a'-'A')] |= bit
		}
	}
	for i, kw := range healthASCIIMarkers {
		bit := uint32(1) << uint(i)
		setASCII(&healthTextFirstByte, kw[0], bit)
		setASCII(&healthTextSecondByte, kw[1], bit)
	}
	base := uint(len(healthASCIIMarkers))
	for i, kw := range healthCJKTextMarkers {
		bit := uint32(1) << (base + uint(i))
		healthTextFirstByte[kw[0]] |= bit
		healthTextSecondByte[kw[1]] |= bit
	}
}

func hasPrefixHealthMarkerFold(s, lower string) bool {
	if len(s) < len(lower) {
		return false
	}
	for i := 0; i < len(lower); i++ {
		c := s[i]
		if lower[i] == ' ' {
			if c != ' ' && c != '-' && c != '_' {
				return false
			}
			continue
		}
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != lower[i] {
			return false
		}
	}
	return true
}

// MatchesLegacyHealthText reports whether hay hits the pre-relabel health markers.
func MatchesLegacyHealthText(hay string) bool {
	n := len(hay)
	if n < 6 {
		return false
	}
	nASCII := len(healthASCIIMarkers)
	for i := 0; i < n-5; i++ {
		mask := healthTextFirstByte[hay[i]] & healthTextSecondByte[hay[i+1]]
		for mask != 0 {
			tz := bits.TrailingZeros32(mask)
			mask &= mask - 1
			if tz < nASCII {
				if hasPrefixHealthMarkerFold(hay[i+2:], healthASCIIMarkers[tz][2:]) {
					return true
				}
			} else if strings.HasPrefix(hay[i+2:], healthCJKTextMarkers[tz-nASCII][2:]) {
				return true
			}
		}
	}
	return false
}

func hasAnyFoldOrCJK(s string, ascii, cjk []string) bool {
	if s == "" {
		return false
	}
	low := strings.ToLower(strings.TrimSpace(s))
	for _, tok := range ascii {
		if strings.Contains(low, tok) {
			return true
		}
	}
	for _, tok := range cjk {
		if strings.Contains(s, tok) {
			return true
		}
	}
	return false
}

// IsHealthTag reports whether a structured domain, space, or category tag denotes health.
func IsHealthTag(s string) bool { return hasAnyFoldOrCJK(s, healthTagASCII, healthTagCJK) }

// IsPersonalSpaceTag reports whether a structured origin space denotes a personal/life space.
func IsPersonalSpaceTag(s string) bool { return hasAnyFoldOrCJK(s, lifeSpaceASCII, lifeTagCJK) }

// IsKnownPublicDomain reports whether raw is empty or a known non-private domain.
func IsKnownPublicDomain(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", Work, General, "workspace":
		return true
	}
	return false
}

// ClassifyPrivacy is the SINGLE privacy classification entry point across all exits.
// Strictest-tier-wins on conflicting tags; folds portrait dimension, pre-relabel health
// text fallback (DomainRelabelVersion < 1), and backing source entry inheritance.
func ClassifyPrivacy(in PrivacyInput) PrivacyTier {
	tier := PrivacyWorkOrGeneral
	if dim := strings.ToLower(strings.TrimSpace(in.PortraitDim)); dim != "" {
		switch dim {
		case PortraitDimHealthLifestyle:
			return PrivacyOwnerHealth
		case PortraitDimNonWorkInterests, PortraitDimEmotionStress, PortraitDimRelationshipsFamily, PortraitDimFinanceLegal:
			tier = MaxPrivacyTier(tier, PrivacyOwnerLife)
		}
	}
	knownPublic := IsKnownPublicDomain(in.Domain)
	if !knownPublic && IsHealthTag(in.Domain) {
		return PrivacyOwnerHealth
	}
	for _, sp := range in.OriginSpaces {
		if sp != "" && IsHealthTag(sp) {
			return PrivacyOwnerHealth
		}
	}
	for _, c := range in.Categories {
		if c != "" && IsHealthTag(c) {
			return PrivacyOwnerHealth
		}
	}
	if !knownPublic {
		tier = MaxPrivacyTier(tier, PrivacyOwnerLife)
	}
	for _, c := range in.Categories {
		if c != "" && (CategoryOf(c) != "" || hasAnyFoldOrCJK(c, lifeCatASCII, lifeTagCJK)) {
			tier = MaxPrivacyTier(tier, PrivacyOwnerLife)
		}
	}
	if !in.WorkMethod {
		for _, sp := range in.OriginSpaces {
			if sp != "" && IsPersonalSpaceTag(sp) {
				tier = MaxPrivacyTier(tier, PrivacyOwnerLife)
			}
		}
	}
	if in.LegacyHealthFallback && !in.GuardrailExempt {
		if matchesAnyHealth(in.Domain) || matchesAnyHealth(in.OriginSpaces...) ||
			matchesAnyHealth(in.Categories...) || matchesAnyHealth(in.Entities...) || matchesAnyHealth(in.Texts...) {
			return PrivacyOwnerHealth
		}
	}
	for _, src := range in.Sources {
		if src == nil {
			continue
		}
		if st := ClassifyEntryPrivacy(src, in.LegacyHealthFallback); st != PrivacyUnset {
			if tier = MaxPrivacyTier(tier, st); tier == PrivacyOwnerHealth {
				return PrivacyOwnerHealth
			}
		}
	}
	return tier
}

func matchesAnyHealth(ss ...string) bool {
	for _, s := range ss {
		if len(s) >= 6 && MatchesLegacyHealthText(s) {
			return true
		}
	}
	return false
}

// ClassifyEntryPrivacy classifies one Entry through ClassifyPrivacy, including pre-relabel
// health text fallback and optional backing source/member entries.
func ClassifyEntryPrivacy(e *Entry, legacyHealthFallback bool, extraSources ...*Entry) PrivacyTier {
	if e == nil {
		return PrivacyUnset
	}
	exempt := IsGuardrailExempt(e) && CanExemptGuardrail(e)
	var spaces []string
	if sp := strings.TrimSpace(e.OriginSpace); sp != "" && !exempt {
		spaces = []string{sp}
	}
	var texts, ents []string
	if legacyHealthFallback && !exempt {
		texts = []string{e.Text, e.Choice, e.Situation, e.Pitfall, e.Fix, e.TaskHint, e.Impact.Action, e.Impact.Moment}
		if e.Commitment != nil {
			texts = append(texts, e.Commitment.What)
		}
		if e.User != nil {
			texts = append(texts, e.User.Text)
		}
		ents = []string{e.ID, e.OriginSpace, e.Type, e.Subject, e.Target, e.Object}
		for _, sc := range e.Scopes {
			ents = append(ents, sc.Name)
		}
	}
	return ClassifyPrivacy(PrivacyInput{
		Domain:               e.Domain,
		Categories:           e.Cats(),
		OriginSpaces:         spaces,
		WorkMethod:           IsWorkMethodFacet(e.Facet),
		GuardrailExempt:      exempt,
		LegacyHealthFallback: legacyHealthFallback && !exempt,
		Texts:                texts,
		Entities:             ents,
		Sources:              extraSources,
	})
}

// ClassifyEntryInMap classifies e along with all of its live Members from entries.
func ClassifyEntryInMap(entries map[string]*Entry, e *Entry, legacyHealthFallback bool) PrivacyTier {
	if e == nil {
		return PrivacyUnset
	}
	var members []*Entry
	if entries != nil {
		for _, mid := range e.Members {
			if m := entries[mid]; m != nil && m.Live() {
				members = append(members, m)
			}
		}
	}
	return ClassifyEntryPrivacy(e, legacyHealthFallback, members...)
}

// ClassifyEntryOwnPrivacy classifies one Entry from its own structured fields.
func ClassifyEntryOwnPrivacy(e *Entry) PrivacyTier { return ClassifyEntryPrivacy(e, false) }

// PrivacyTierToWireDomain maps a raw domain and PrivacyTier to the closed wire domain.
func PrivacyTierToWireDomain(rawDomain string, tier PrivacyTier) string {
	switch tier {
	case PrivacyOwnerHealth:
		return Health
	case PrivacyOwnerLife:
		return Life
	default:
		if d := strings.ToLower(strings.TrimSpace(rawDomain)); d == Work || d == "workspace" {
			return Work
		}
		return General
	}
}

// EnsureHubSensitiveCategories ensures life/health wire entries carry an existing Hub
// sceneuse category (health/finance/relationships/emotion/legal_id; no new values) so
// legacy Hubs checking only len(Categories) > 0 still gate them on unfiltered full sync.
func EnsureHubSensitiveCategories(cats []string, tier PrivacyTier) []string {
	switch tier {
	case PrivacyOwnerHealth:
		if slices.Contains(cats, CatHealth) {
			return cats
		}
		out := append(slices.Clone(cats), CatHealth)
		slices.Sort(out)
		return out
	case PrivacyOwnerLife:
		for _, c := range cats {
			if CategoryOf(c) != "" {
				return cats
			}
		}
		out := append(slices.Clone(cats), CatRelationships)
		slices.Sort(out)
		return out
	default:
		return cats
	}
}

// AllowInScene is the SINGLE scene-authorization gate shared across all exits.
// PrivacyUnset (0) is ALWAYS denied so unclassified outbound items fail closed.
func AllowInScene(tier PrivacyTier, req SceneRequest) bool {
	if tier == PrivacyUnset {
		return false
	}
	if req.Mode == InjectStanding {
		return tier == PrivacyWorkOrGeneral
	}
	if tier == PrivacyWorkOrGeneral {
		return true
	}
	if !req.AllowLife {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(req.Domain)) {
	case "", General:
	case Life, "personal":
		if tier != PrivacyOwnerLife {
			return false
		}
	case Health:
		if tier != PrivacyOwnerHealth {
			return false
		}
	default:
		return false
	}
	if sc := strings.ToLower(strings.TrimSpace(req.CallerScene)); sc != "" {
		switch sc {
		case SceneOwnerMain, SceneOwnerLeader, SceneOwnerPrivateSpace:
			return true
		case SceneThirdPartyExt:
			want := Life
			if tier == PrivacyOwnerHealth {
				want = Health
			}
			for _, a := range req.AuthorizedTiers {
				if strings.EqualFold(strings.TrimSpace(a), want) {
					return true
				}
			}
			return false
		default:
			return false
		}
	}
	return req.IsOwnerPrivateSpace && tier == PrivacyOwnerLife
}

// ReconcileDomain merges two domain tags without silently downgrading health or life to work.
func ReconcileDomain(cur, incoming string, workMethod bool) string {
	norm := func(d string) string {
		switch strings.ToLower(strings.TrimSpace(d)) {
		case Health:
			return Health
		case Life:
			return Life
		default:
			return Work
		}
	}
	c, inc := norm(cur), norm(incoming)
	if c == Health || inc == Health {
		return Health
	}
	if c == Life || (!workMethod && inc == Life) {
		return Life
	}
	return Work
}
