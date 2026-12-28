package memsrc

import (
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/norm"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/settle"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/store"
)

// NoLossReport summarizes zero-loss verification when migrating from a baseline
// standing set (e.g. applicability 32 KB) to the hard-only nucleus4k profile.
type NoLossReport struct {
	Pass                      bool     `json:"pass"`
	BaselineStandingCount     int      `json:"baseline_standing_count"`
	Nucleus4KStandingCount    int      `json:"nucleus4k_standing_count"`
	Nucleus4KStandingBytes    int      `json:"nucleus4k_standing_bytes"`
	Nucleus4KOtherCount       int      `json:"nucleus4k_other_count"`
	Nucleus4KOtherBytes       int      `json:"nucleus4k_other_bytes"`
	Nucleus4KMainWarnBytes    int      `json:"nucleus4k_main_warn_bytes"`
	Nucleus4KOtherWarnBytes   int      `json:"nucleus4k_other_warn_bytes"`
	OverMainWatermark         bool     `json:"over_main_watermark"`
	OverOtherWatermark        bool     `json:"over_other_watermark"`
	RetainedInStandingCount   int      `json:"retained_in_standing_count"`
	RetainedInRecallCount     int      `json:"retained_in_recall_count"`
	CoverageRate              float64  `json:"coverage_rate"`
	LostIDs                   []string `json:"lost_ids,omitempty"`
	LowRankMigratedIDs        []string `json:"low_rank_migrated_ids,omitempty"`
	StandingLifeOrHealthCount int      `json:"standing_life_or_health_count,omitempty"`
	StandingLimitedWhereCount int      `json:"standing_limited_where_count,omitempty"`
	StandingToolsFacetCount   int      `json:"standing_tools_facet_count,omitempty"`
	ConflictPairs             []string `json:"conflict_pairs,omitempty"`
	RetiredSourceStandingIDs  []string `json:"retired_source_standing_ids,omitempty"`
}

// nucleus4KMainLeaderOnly reports whether a wire Who restriction names only
// the main and leader roles. It is used only for the second size estimate;
// actual conversation filtering remains the Hub's job.
func nucleus4KMainLeaderOnly(w *settle.WireWho) bool {
	if w == nil || w.Mode != settle.WireModeLimited || len(w.Executors) == 0 {
		return false
	}
	for _, role := range w.Executors {
		if role != "main" && role != "leader" {
			return false
		}
	}
	return true
}

// VerifyZeroLossPool evaluates the four zero-loss invariants comparing
// baselineActiveIDs against the complete nucleus4k memory.entries pool:
//   - Standing hygiene: zero life/health domain, zero where.mode=="limited",
//     and zero tools-facet entries in the standing nucleus;
//   - Zero loss & recall rank floor: baselineStandingCount > 0, every baseline
//     standing ID is present in standing or active recall, and every migrated
//     active recall entry carries rank >= Nucleus4KDemotedRankMin (760);
//   - Zero mutually conflicting hard rules and zero explicitly retired source
//     references in standing.
func VerifyZeroLossPool(baselineActiveIDs []string, pool []Entry, activeSources map[string]bool) NoLossReport {
	rep := NoLossReport{
		Nucleus4KMainWarnBytes:  Nucleus4KMainWarnBytes,
		Nucleus4KOtherWarnBytes: Nucleus4KOtherWarnBytes,
	}
	retiredIdx := entry.NewRetiredSourceIndex(activeSources)
	standingByID := make(map[string]Entry)
	recallActiveByID := make(map[string]Entry)
	var standingCands []Candidate
	for _, e := range pool {
		if e.Standing {
			standingByID[e.ID] = e
			rep.Nucleus4KStandingCount++
			wireBytes := len(e.Text) + residentOverhead
			if e.ID != "" {
				wireBytes = len(e.Text) + len(e.ID) + 8
			}
			rep.Nucleus4KStandingBytes += wireBytes
			if !nucleus4KMainLeaderOnly(e.Who) {
				rep.Nucleus4KOtherCount++
				rep.Nucleus4KOtherBytes += wireBytes
			}
			dom := strings.ToLower(strings.TrimSpace(e.Domain))
			if dom == "" {
				dom = deriveWireDomain(nil, e)
			}
			if dom == WireDomainLife || dom == WireDomainHealth {
				rep.StandingLifeOrHealthCount++
			}
			if e.Where != nil && strings.EqualFold(strings.TrimSpace(e.Where.Mode), settle.WireModeLimited) {
				rep.StandingLimitedWhereCount++
			}
			if strings.EqualFold(strings.TrimSpace(e.Facet), string(entry.Tools)) {
				rep.StandingToolsFacetCount++
			}
			standingCands = append(standingCands, Candidate{
				ID:       e.ID,
				Text:     e.Text,
				Facet:    e.Facet,
				Subjects: e.Subjects,
				Hard:     strings.HasPrefix(strings.TrimSpace(e.Text), HardTag) || e.Layer == WireLayerInteractionRule,
				Last:     e.UpdatedAt,
			})
			if retiredIdx != nil {
				if _, retired := retiredIdx.Match(e.Text); retired {
					rep.RetiredSourceStandingIDs = append(rep.RetiredSourceStandingIDs, e.ID)
				}
			}
			continue
		}
		if e.Status == "active" {
			recallActiveByID[e.ID] = e
		}
	}

	// Check standing set for mutually conflicting hard rules.
	if len(standingCands) >= 2 {
		_, superseded := arbitrateConflictingStanding(standingCands)
		if len(superseded) > 0 {
			losers := make([]string, 0, len(superseded))
			for id := range superseded {
				losers = append(losers, id)
			}
			sort.Strings(losers)
			for _, id := range losers {
				rep.ConflictPairs = append(rep.ConflictPairs, id+"<"+superseded[id])
			}
		}
	}

	// Deduplicate baseline IDs while keeping deterministic order.
	seenBase := make(map[string]bool, len(baselineActiveIDs))
	uniqBase := make([]string, 0, len(baselineActiveIDs))
	for _, id := range baselineActiveIDs {
		id = strings.TrimSpace(id)
		if id == "" || seenBase[id] {
			continue
		}
		seenBase[id] = true
		uniqBase = append(uniqBase, id)
	}
	rep.BaselineStandingCount = len(uniqBase)
	for _, id := range uniqBase {
		if _, ok := standingByID[id]; ok {
			rep.RetainedInStandingCount++
			continue
		}
		if rec, ok := recallActiveByID[id]; ok {
			rep.RetainedInRecallCount++
			if rec.Rank < Nucleus4KDemotedRankMin {
				rep.LowRankMigratedIDs = append(rep.LowRankMigratedIDs, id)
			}
			continue
		}
		rep.LostIDs = append(rep.LostIDs, id)
	}
	if rep.BaselineStandingCount > 0 {
		rep.CoverageRate = float64(rep.RetainedInStandingCount+rep.RetainedInRecallCount) / float64(rep.BaselineStandingCount)
	}
	rep.OverMainWatermark = rep.Nucleus4KStandingBytes > rep.Nucleus4KMainWarnBytes
	rep.OverOtherWatermark = rep.Nucleus4KOtherBytes > rep.Nucleus4KOtherWarnBytes
	rep.Pass = rep.BaselineStandingCount > 0 &&
		len(rep.LostIDs) == 0 &&
		len(rep.LowRankMigratedIDs) == 0 &&
		rep.StandingLifeOrHealthCount == 0 &&
		rep.StandingLimitedWhereCount == 0 &&
		rep.StandingToolsFacetCount == 0 &&
		len(rep.ConflictPairs) == 0 &&
		len(rep.RetiredSourceStandingIDs) == 0
	return rep
}

// nucleus4KResident keeps eligibility independent of rendered size. Every
// ledger-hard candidate that survives the shared gates enters standing, plus
// at most one general profile line. All other candidates stay in dynamic
// recall; there is no aggregate-budget or segment-budget rejection.
func nucleus4KResident(cands []Candidate, _ int, asOfDay string, wantTrace bool, opts ResidentOptions) ([]Candidate, []entry.ExitTraceItem) {
	retiredIdx := entry.NewRetiredSourceIndex(opts.ActiveSources)

	var allInput []Candidate
	excludedReason := make(map[string]string)
	excludedCoveredBy := make(map[string]string)
	excludedDisp := make(map[string]string)
	recordExcl := func(c Candidate, disp, reason, covBy string) {
		if c.ID == "" {
			return
		}
		if _, exists := excludedReason[c.ID]; exists {
			return
		}
		excludedDisp[c.ID] = disp
		excludedReason[c.ID] = reason
		if covBy != "" {
			excludedCoveredBy[c.ID] = covBy
		}
	}

	// Phase 0: generic safety, scope, privacy and retirement admission.
	eligible := make([]Candidate, 0, len(cands))
	for _, c := range cands {
		if strings.TrimSpace(c.Text) == "" {
			continue
		}
		c.Bucket = c.bucket()
		if wantTrace {
			allInput = append(allInput, c)
		}
		if disp, reason, covBy, ok := nucleus4KCheckPhase0Admission(c, asOfDay, opts, retiredIdx); !ok {
			recordExcl(c, disp, reason, covBy)
			continue
		}
		eligible = append(eligible, c)
	}

	// Phase 1: arbitrate mutually exclusive standing hard rules.
	arbitrated, superseded := arbitrateConflictingStanding(eligible)
	for _, c := range eligible {
		if winID, lost := superseded[c.ID]; lost {
			recordExcl(c, entry.ExitDispExcluded, "superseded_conflict", winID)
		}
	}

	var profilePool, hardPool []Candidate
	for _, c := range arbitrated {
		// BucketHot can be a recall-only duplicate for a disqualified rule; the
		// original ledger candidate carries the permanent standing status.
		if c.LedgerStatus == entry.LedgerStatusHard && c.Bucket != BucketHot {
			if c.IsConfirmedHard() || c.DirectEvidenceConfirmed {
				hardPool = append(hardPool, c)
			} else {
				recordExcl(c, entry.ExitDispRecallOnly, entry.ExitReasonAutoHardNoUserQuote, "")
			}
			continue
		}
		if !c.FromLedger && nucleus4KIsCoreIdentity(c) {
			profilePool = append(profilePool, c)
			continue
		}
		recordExcl(c, entry.ExitDispRecallOnly, "nucleus4k_non_nucleus_recall_only", "")
	}

	sortPool := func(pool []Candidate, hotOrder bool) {
		sort.SliceStable(pool, func(i, j int) bool {
			a, b := pool[i], pool[j]
			ah := a.IsConfirmedHard() || a.Pinned
			bh := b.IsConfirmedHard() || b.Pinned
			if ah != bh {
				return ah
			}
			if hotOrder {
				ab := a.Bucket == BucketHot
				bb := b.Bucket == BucketHot
				if ab != bb {
					return ab
				}
			}
			if a.RecentViol14d != b.RecentViol14d {
				return a.RecentViol14d > b.RecentViol14d
			}
			if a.ViolationCount != b.ViolationCount {
				return a.ViolationCount > b.ViolationCount
			}
			if !hotOrder {
				ca, cb := standingImportanceClass(a), standingImportanceClass(b)
				if ca != cb {
					return ca > cb
				}
				sa, sb := isUserSovereignStanding(a), isUserSovereignStanding(b)
				if sa != sb {
					return sa
				}
			}
			if a.Score != b.Score {
				return a.Score > b.Score
			}
			if a.Days != b.Days {
				return a.Days > b.Days
			}
			if a.Last != b.Last {
				return a.Last > b.Last
			}
			return a.ID < b.ID
		})
	}
	sortPool(profilePool, false)
	sortPool(hardPool, true)
	if len(profilePool) > 1 {
		for _, c := range profilePool[1:] {
			recordExcl(c, entry.ExitDispRecallOnly, "nucleus4k_non_nucleus_recall_only", "")
		}
	}

	dedup := newApplicabilityGlobalDedup(32)
	chosen := make([]Candidate, 0, len(hardPool)+1)
	chosenIDs := make(map[string]bool, len(hardPool)+1)
	admit := func(c Candidate) {
		if c.ID != "" && chosenIDs[c.ID] {
			recordExcl(c, entry.ExitDispCoveredByStanding, "", c.ID)
			return
		}
		ck := newCandidateCoverageKey(c)
		if priorID, dup := dedup.checkDuplicate(c, &ck, true); dup {
			recordExcl(c, entry.ExitDispCoveredByStanding, "", priorID)
			return
		}
		chosen = append(chosen, c)
		if c.ID != "" {
			chosenIDs[c.ID] = true
		}
		dedup.add(c, &ck)
	}
	if len(profilePool) > 0 {
		admit(profilePool[0])
	}
	for _, c := range hardPool {
		admit(c)
	}

	if !wantTrace {
		return chosen, nil
	}
	traces := make([]entry.ExitTraceItem, 0, len(allInput))
	tracedID := make(map[string]bool, len(allInput))
	for _, c := range allInput {
		if c.ID != "" {
			if tracedID[c.ID] {
				continue
			}
			tracedID[c.ID] = true
		}
		kind := c.TraceKind
		if kind == "" {
			kind = TraceKindEntry
		}
		tr := entry.ExitTraceItem{
			ID:   c.ID,
			Kind: kind,
			Text: tracePreview(c.Text),
		}
		if chosenIDs[c.ID] {
			tr.Disposition = entry.ExitDispStanding
			tr.Slot = Nucleus4KSlot
		} else if disp, ok := excludedDisp[c.ID]; ok {
			tr.Disposition = disp
			tr.ExcludeReason = excludedReason[c.ID]
			tr.CoveredBy = excludedCoveredBy[c.ID]
		} else {
			tr.Disposition = entry.ExitDispRecallOnly
			tr.ExcludeReason = "nucleus4k_non_nucleus_recall_only"
		}
		traces = append(traces, tr)
	}
	return chosen, traces
}

// nucleus4KCheckPhase0Admission applies the shared Phase 0 generic admission
// filters to standing candidates.
func nucleus4KCheckPhase0Admission(c Candidate, asOfDay string, opts ResidentOptions, retiredIdx *entry.RetiredSourceIndex) (disp, reason, covBy string, ok bool) {
	// Shared lineage tombstone gate.
	if len(opts.Tombstones) > 0 && matchesLineageTombstone(c, opts.Tombstones) {
		return entry.ExitDispExcluded, entry.ExitReasonLedgerTombstoned, "", false
	}
	// Hub rulebook dedup gate.
	if len(opts.HubRulebook) > 0 {
		if matched, rbRef := matchesHubRulebook(c, opts.HubRulebook); matched {
			return entry.ExitDispCoveredByStanding, entry.ExitReasonSupersededByAuthority, rbRef, false
		}
	}
	// Retired source reference guard (explicit-retired-only against opts.ActiveSources).
	if retiredIdx != nil {
		if _, retired := retiredIdx.Match(c.Text); retired {
			return entry.ExitDispExcluded, "retired_source_ref", "", false
		}
	}
	// Personal detail items stay in on-demand entity recall rather than the 4 KB nucleus.
	if c.PersonalDetail {
		return entry.ExitDispRecallOnly, "nucleus4k_personal_detail_recall_only", "", false
	}
	// Rule 1: tools / env_procedure -> dynamic recall only.
	if strings.EqualFold(strings.TrimSpace(c.Facet), string(entry.Tools)) ||
		c.MemoryClassV06 == string(entry.ClassEnvProcedure) {
		return entry.ExitDispRecallOnly, "nucleus4k_tools_recall_only", "", false
	}
	// Rule 2: non-universal where (limited/scoped) -> dynamic recall only.
	if !nucleus4KWhereUniversal(c, asOfDay, opts) {
		return entry.ExitDispRecallOnly, "nucleus4k_scoped_recall_only", "", false
	}
	// Rule 3: non-general domain (work / life / health) or sensitive life/health/portrait
	// subject tags -> dynamic recall only (aligned with Hub standing privacy policy).
	dom := deriveCandidateDomain(c)
	if (dom != "" && dom != WireDomainGeneral) || hasNucleus4KSensitiveSubject(c.Subjects) {
		return entry.ExitDispRecallOnly, "nucleus4k_domain_recall_only", "", false
	}
	return "", "", "", true
}

func hasNucleus4KSensitiveSubject(subjects []string) bool {
	for _, raw := range subjects {
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case "life", "生活", "health", "健康", "track:life", "track:health":
			return true
		}
	}
	return false
}

func deriveCandidateDomain(c Candidate) string {
	if dom := strings.ToLower(strings.TrimSpace(c.Domain)); dom != "" {
		if dom == WireDomainLife && hasHealthCategoryOrSubject(nil, c.Subjects) {
			return WireDomainHealth
		}
		return dom
	}
	return deriveWireDomain(nil, Entry{
		Facet:    c.Facet,
		Subjects: c.Subjects,
		Text:     c.Text,
	})
}

func nucleus4KIsCoreIdentity(c Candidate) bool {
	if c.BasicIdentity {
		return true
	}
	if c.Bucket == BucketProfile && !c.PersonalDetail && !c.Hard && !c.Pinned {
		return true
	}
	return false
}

// nucleus4KWhereUniversal checks the pure generic location admission rule on the
// single production path (Scope + applicability fold): scoped or limited entries
// stay in dynamic recall.
func nucleus4KWhereUniversal(c Candidate, asOfDay string, opts ResidentOptions) bool {
	if sc := strings.ToLower(strings.TrimSpace(c.Scope)); sc != "" && sc != "global" && sc != "any" {
		return false
	}
	if c.ApplicabilityReading != nil {
		w := memsrcFoldForWire(opts.ClaimsSource, c.ID, *c.ApplicabilityReading, c.ApplicabilityCorrections, asOfDay, false)
		if w.Where.Mode == settle.WireModeLimited {
			return false
		}
	}
	return true
}

// arbitrateConflictingStanding detects mutually exclusive standing rules on the
// same topic/object with opposing permission/prohibition polarity and retains the
// higher-authority (or newer) rule while recording superseded loser IDs -> winner ID.
// Purely generic: relies on structural permission polarity and entry.ClassifyPermissionPolarity.
func arbitrateConflictingStanding(cands []Candidate) (kept []Candidate, superseded map[string]string) {
	if len(cands) < 2 {
		return cands, nil
	}
	type indexed struct {
		origIdx  int
		cand     Candidate
		pol      int // +1 permissive/grant, -1 restrictive/forbid, 0 neutral
		stemSet  norm.BigramSet
		subjects map[string]bool
	}
	items := make([]indexed, len(cands))
	for i, c := range cands {
		pol := candidateConflictPolarity(c)
		stem := stripConflictPolarityCues(StripStandingTag(c.Text))
		subs := make(map[string]bool, len(c.Subjects)+len(c.AnchorTerms))
		for _, s := range c.Subjects {
			if low := strings.ToLower(strings.TrimSpace(s)); low != "" && !strings.HasPrefix(low, "track:") {
				subs[low] = true
			}
		}
		for _, a := range c.AnchorTerms {
			if low := strings.ToLower(strings.TrimSpace(a)); low != "" {
				subs[low] = true
			}
		}
		items[i] = indexed{
			origIdx:  i,
			cand:     c,
			pol:      pol,
			stemSet:  norm.NewBigramSet(stem),
			subjects: subs,
		}
	}

	// Sort a working index by authority/recency descending so earlier items strictly beat later ones.
	order := make([]int, len(items))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(i, j int) bool {
		return conflictWinnerBefore(items[order[i]].cand, items[order[j]].cand)
	})

	superseded = make(map[string]string)
	dropped := make([]bool, len(items))
	var winners []int

	for _, idx := range order {
		cur := items[idx]
		lostTo := ""
		for _, wIdx := range winners {
			win := items[wIdx]
			if cur.cand.ID != "" && cur.cand.ID == win.cand.ID {
				continue
			}
			if candidatesMutuallyConflicting(win.cand, win.pol, win.stemSet, win.subjects, cur.cand, cur.pol, cur.stemSet, cur.subjects) {
				lostTo = win.cand.ID
				if lostTo == "" {
					lostTo = "conflict_winner"
				}
				break
			}
		}
		if lostTo != "" {
			dropped[idx] = true
			if cur.cand.ID != "" {
				superseded[cur.cand.ID] = lostTo
			}
			continue
		}
		winners = append(winners, idx)
	}

	if len(superseded) == 0 {
		return cands, nil
	}
	kept = make([]Candidate, 0, len(cands)-len(superseded))
	for i, c := range cands {
		if !dropped[i] {
			kept = append(kept, c)
		}
	}
	return kept, superseded
}

func conflictWinnerBefore(a, b Candidate) bool {
	if a.DemotedByConflict != b.DemotedByConflict {
		return !a.DemotedByConflict
	}
	aa, ba := conflictAuthorityRank(a), conflictAuthorityRank(b)
	if aa != ba {
		return aa > ba
	}
	if a.Last != b.Last {
		return a.Last > b.Last
	}
	if a.Score != b.Score {
		return a.Score > b.Score
	}
	if a.Days != b.Days {
		return a.Days > b.Days
	}
	return a.ID < b.ID
}

func conflictAuthorityRank(c Candidate) int {
	switch {
	case c.IsConfirmedHard():
		return 5
	case c.Pinned:
		return 4
	case c.UserEdited:
		return 3
	case c.UserOwned || c.SeedConfirmed:
		return 2
	case c.Hard:
		return 1
	default:
		return 0
	}
}

func candidatesMutuallyConflicting(
	a Candidate, aPol int, aStem norm.BigramSet, aSubs map[string]bool,
	b Candidate, bPol int, bStem norm.BigramSet, bSubs map[string]bool,
) bool {
	if aPol == 0 || bPol == 0 || aPol == bPol {
		return false
	}
	// Require opposite polarity AND substantive topic overlap (either high stem
	// Jaccard similarity or shared subject/anchor plus moderate stem overlap).
	if aStem.Len() == 0 || bStem.Len() == 0 {
		return false
	}
	if norm.JaccardSetsAtLeast(aStem, bStem, 0.45) {
		return true
	}
	sharedSub := false
	for k := range aSubs {
		if bSubs[k] {
			sharedSub = true
			break
		}
	}
	if sharedSub && norm.JaccardSetsAtLeast(aStem, bStem, 0.25) {
		return true
	}
	return false
}

var (
	// Multi-character unambiguous Chinese prohibition prefixes scoped exclusively to
	// nucleus4k standing conflict arbitration (keeps the global entry polarity
	// classifier untouched for legacy/core15). Excludes "不准" to avoid matching
	// "不准确" ("inaccurate").
	nucleus4KMultiCharProhibitRe = regexp.MustCompile(
		`(?:不允许|不许|不准许)[^，。；,.;]{0,10}(?:直接|自动|擅自|强推|推送|直推|外发|发送|删除|删改|合并|合入|部署|发布|轮换|修改凭据|放行|跳过确认|免确认)`)
	// Single-character Chinese prohibition prefixes MUST sit immediately before
	// the guarded action verb (zero spacing) and never inside compounds such as
	// "特别"/"别人"/"区别"/"分别".
	nucleus4KAdjacentProhibitRe = regexp.MustCompile(
		`(?:别再?|勿)(?:直接|自动|擅自|强推|推送|直推|外发|发送|删除|删改|合并|合入|部署|发布|轮换|修改凭据|放行|跳过确认|免确认)`)
)

func isBieCompoundLeadRune(r rune) bool {
	switch r {
	case '特', '区', '分', '个', '识', '判', '差', '告', '离', '类', '级', '性', '国', '派', '系', '有', '无':
		return true
	default:
		return false
	}
}

func hasNucleus4KChineseProhibitPrefix(text string) bool {
	if nucleus4KMultiCharProhibitRe.MatchString(text) {
		return true
	}
	for _, loc := range nucleus4KAdjacentProhibitRe.FindAllStringIndex(text, -1) {
		start := loc[0]
		if strings.HasPrefix(text[start:], "别") && start > 0 {
			prev, _ := utf8.DecodeLastRuneInString(text[:start])
			if isBieCompoundLeadRune(prev) {
				continue
			}
		}
		return true
	}
	return false
}

// candidateConflictPolarity maps structural PermissionPolarity directly (treating
// explicit PermissionNeutral as 0 without falling back), checks nucleus4k's local
// precise Chinese prohibition prefixes, and delegates remaining unclassified
// candidates to entry.ClassifyPermissionPolarity.
func candidateConflictPolarity(c Candidate) int {
	switch strings.ToLower(strings.TrimSpace(c.PermissionPolarity)) {
	case entry.PermissionGrantOrRelax:
		return 1
	case entry.PermissionRestrictOrVerify:
		return -1
	case entry.PermissionNeutral:
		return 0
	}
	clean := StripStandingTag(c.Text)
	if hasNucleus4KChineseProhibitPrefix(clean) {
		return -1
	}
	switch entry.ClassifyPermissionPolarity(clean, "") {
	case entry.PermissionGrantOrRelax:
		return 1
	case entry.PermissionRestrictOrVerify:
		return -1
	default:
		return 0
	}
}

func stripConflictPolarityCues(text string) string {
	low := strings.ToLower(text)
	for _, cue := range conflictStemStripPhrases {
		low = strings.ReplaceAll(low, cue, " ")
	}
	return strings.TrimSpace(low)
}

// conflictStemStripPhrases removes common permission/prohibition boilerplate so
// topic-overlap Jaccard compares the action/target rather than the polarity verb.
// Never used for polarity classification (see candidateConflictPolarity).
var conflictStemStripPhrases = []string{
	"must not", "do not", "don't", "never ", "forbid", "prohibit", "block ", "require approval", "ask before", "confirm before",
	"without asking", "without confirmation", "auto-approve", "automatically ", "skip confirmation", "allow ", "permit ", "directly ", "freely ",
	"不允许", "不能", "严禁", "禁止", "不得", "切勿", "不要", "不可", "必须先确认", "未经确认不得", "先询问再",
	"无需确认", "跳过确认", "免确认", "自动执行", "直接执行", "可直接", "允许", "放行",
}

// nucleus4KDemotedRankForEntry computes a deterministic recall rank in
// [Nucleus4KDemotedRankMin, Nucleus4KDemotedRankMax] (760..880) for active
// curated entries migrated to the dynamic recall pool under StandingProfileNucleus4K.
func nucleus4KDemotedRankForEntry(st *store.State, e *entry.Entry, baseRank int) int {
	if e == nil {
		return baseRank
	}
	if !nucleus4KEligibleForDemotedFloor(st, e) {
		return baseRank
	}
	bonus := 0
	if st.EntryHard(e) {
		bonus += 60
	}
	if e.Pinned {
		bonus += 40
	}
	if entry.IsTrueUserOwned(e) || (e.User != nil && strings.TrimSpace(e.User.Text) != "") {
		bonus += 30
	}
	if e.Facet == entry.Tools || e.EffectiveMemoryClass() == entry.ClassEnvProcedure {
		bonus += 20
	}
	r := Nucleus4KDemotedRankMin + bonus
	if r > Nucleus4KDemotedRankMax {
		r = Nucleus4KDemotedRankMax
	}
	if baseRank > r {
		return min(baseRank, Nucleus4KDemotedRankMax)
	}
	return r
}

func nucleus4KEligibleForDemotedFloor(st *store.State, e *entry.Entry) bool {
	if e == nil {
		return false
	}
	if StatusInState(st, e) == "active" {
		return true
	}
	if st.EntryHard(e) || e.Pinned || (e.User != nil && strings.TrimSpace(e.User.Text) != "") || entry.IsTrueUserOwned(e) || userConfirmedRight(e) {
		return true
	}
	return false
}

// nucleus4KDemotedRankForSynthetic clamps high-value synthetic recall entries
// (ledger rules, overview contracts/principles/guardrails, portrait claims) into
// [Nucleus4KDemotedRankMin, Nucleus4KDemotedRankMax] (760..880) under nucleus4k.
func nucleus4KDemotedRankForSynthetic(baseRank int, hard, confirmed bool) int {
	r := Nucleus4KDemotedRankMin + 20
	if confirmed {
		r += 40
	}
	if hard {
		r += 60
	}
	if r > Nucleus4KDemotedRankMax {
		r = Nucleus4KDemotedRankMax
	}
	if baseRank > r {
		return min(baseRank, Nucleus4KDemotedRankMax)
	}
	return r
}
