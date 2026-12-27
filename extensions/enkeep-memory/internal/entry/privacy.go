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
	// Exact canonical tokens for structured domain, category, and space matching (no substring matching).
	healthDomainExact = map[string]bool{
		"health": true, "medical": true, "clinical": true, "健康": true, "医疗": true,
	}
	healthCatExact = map[string]bool{
		"health": true, "medical": true, "clinical": true, "medical_clinic": true, "health_lifestyle": true, "健康": true, "医疗": true,
	}
	lifeCatExact = map[string]bool{
		"finance": true, "relationships": true, "relationship": true, "emotion": true, "legal_id": true,
		"legal": true, "family": true, "personal": true, "life": true,
		"spouse": true, "wife": true, "husband": true, "parent": true, "child": true,
		"sibling": true, "brother": true, "sister": true, "relative": true, "friend": true, "alumni": true,
		"family_of": true, "spouse_of": true, "wife_of": true, "husband_of": true, "parent_of": true,
		"child_of": true, "sibling_of": true, "brother_of": true, "sister_of": true, "relative_of": true,
		"friend_of": true, "alumni_of": true, "personal_of": true,
		"财务": true, "金融": true, "关系": true, "情感": true, "情绪": true, "证件": true, "家庭": true, "生活": true, "私人": true,
	}
	lifeSpaceExact = map[string]bool{
		"life": true, "personal": true, "family": true, "visa": true, "private": true,
		"生活": true, "私人": true, "家庭": true,
	}

	// Pre-relabel transitional health-text guard (unchanged 12 ASCII + 8 CJK markers from main;
	// consulted ONLY in memory.recall while State.DomainRelabelVersion < 1).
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

func spaceSegmentMatches(sp string, exact map[string]bool) bool {
	s := strings.ToLower(strings.TrimSpace(sp))
	if s == "" {
		return false
	}
	if exact[s] {
		return true
	}
	for _, seg := range strings.FieldsFunc(s, func(r rune) bool {
		return r == '/' || r == '-' || r == '_' || r == ':' || r == ' ' || r == '\t'
	}) {
		if exact[seg] {
			return true
		}
	}
	return false
}

// IsHealthTag reports whether a structured domain or category token is an exact health tag.
func IsHealthTag(s string) bool { return healthCatExact[strings.ToLower(strings.TrimSpace(s))] }

// IsHealthSpaceTag reports whether a structured origin space slug has an exact health segment.
func IsHealthSpaceTag(s string) bool { return spaceSegmentMatches(s, healthDomainExact) }

// IsPersonalSpaceTag reports whether a structured origin space slug has an exact personal/life segment.
func IsPersonalSpaceTag(s string) bool { return spaceSegmentMatches(s, lifeSpaceExact) }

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
	domTrim := strings.TrimSpace(in.Domain)
	explicitDomain := domTrim != "" && !strings.EqualFold(domTrim, General)
	// Transitional pre-relabel guard: OriginSpaces heuristics (segment-exact match on main's
	// existing space tokens) apply ONLY when Domain is absent/general; never overwrite an explicit
	// model/relabeled Domain. Delete together with LegacyHealthFallback once #43227 stock
	// relabeling completes.
	useOriginSpace := !explicitDomain
	if !knownPublic && healthDomainExact[strings.ToLower(strings.TrimSpace(in.Domain))] {
		return PrivacyOwnerHealth
	}
	if useOriginSpace {
		for _, sp := range in.OriginSpaces {
			if sp != "" && IsHealthSpaceTag(sp) {
				return PrivacyOwnerHealth
			}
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
		low := strings.ToLower(strings.TrimSpace(c))
		if low != "" && (CategoryOf(low) != "" || lifeCatExact[low]) {
			tier = MaxPrivacyTier(tier, PrivacyOwnerLife)
		}
	}
	if useOriginSpace && !in.WorkMethod {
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

// ClassifyEntryPrivacy classifies one Entry through ClassifyPrivacy, honoring CatsRemoved
// (via e.Cats()) and GuardrailExempt, with optional backing source/member entries.
func ClassifyEntryPrivacy(e *Entry, legacyHealthFallback bool, extraSources ...*Entry) PrivacyTier {
	return ClassifyEntryPrivacyWithAnchors(e, legacyHealthFallback, nil, extraSources...)
}

// EntryPrivacyCategories returns e's effective category tokens for privacy classification,
// honoring CatsRemoved (both canonical and raw names) and GuardrailExempt while retaining
// non-canonical/CJK category names and legacy e.Sensitive values.
func EntryPrivacyCategories(e *Entry) []string {
	if e == nil {
		return nil
	}
	exempt := IsGuardrailExempt(e) && CanExemptGuardrail(e)
	var out []string
	add := func(raw string) {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return
		}
		if canon := CategoryOf(raw); canon != "" {
			if slices.Contains(e.CatsRemoved, canon) || slices.Contains(e.CatsRemoved, raw) {
				return
			}
			if !slices.Contains(out, canon) {
				out = append(out, canon)
			}
			return
		}
		if slices.Contains(e.CatsRemoved, raw) {
			return
		}
		if !slices.Contains(out, raw) {
			out = append(out, raw)
		}
	}
	for _, c := range e.Categories {
		if exempt && c.By != ByUser {
			continue
		}
		add(c.Name)
	}
	if !exempt {
		add(e.Sensitive)
	}
	return out
}

// ClassifyEntryPrivacyWithAnchors is ClassifyEntryPrivacy with optional recall entity anchors
// (consulted ONLY when legacyHealthFallback is true).
func ClassifyEntryPrivacyWithAnchors(e *Entry, legacyHealthFallback bool, extraEntities []string, extraSources ...*Entry) PrivacyTier {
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
		texts = []string{e.Text, e.Choice, e.Situation, e.Object, e.Pitfall, e.Fix, e.TaskHint, e.Impact.Action, e.Impact.Moment}
		if e.Commitment != nil {
			texts = append(texts, e.Commitment.What)
		}
		if e.User != nil {
			texts = append(texts, e.User.Text)
		}
		if len(e.Steps) > 0 {
			texts = append(texts, e.Steps...)
		}
		if len(e.AntiPatterns) > 0 {
			texts = append(texts, e.AntiPatterns...)
		}
		ents = []string{e.ID, e.OriginSpace, e.OriginVersion, e.Type, e.Subject, e.Target, e.Object, e.Impact.Object, e.WorkflowKind, e.LedgerRef, e.First, e.Last, e.Updated}
		for _, sc := range e.Scopes {
			ents = append(ents, sc.Name)
		}
		if len(extraEntities) > 0 {
			ents = append(ents, extraEntities...)
		}
	}
	return ClassifyPrivacy(PrivacyInput{
		Domain:               e.Domain,
		Categories:           EntryPrivacyCategories(e),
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
