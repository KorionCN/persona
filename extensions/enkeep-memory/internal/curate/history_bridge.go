package curate

import (
	"context"
	"errors"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/history"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/kbsrc"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/model"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/norm"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/provenance"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/schema"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/store"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/triage"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/verify"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/voice"
)

// HistoryBridge connects the history executor and zero-model archive replay to the
// daily extraction pipeline (speaker attribution, dailyParts chunking, digest request
// rendering, verify.Window citation checks, fact/observation gates, and Observe).
// It implements history.BatchProcessor so internal/history never imports internal/curate.
type HistoryBridge struct {
	c *Curator

	mu          sync.Mutex
	cachedReady bool
	cachedOwner []string
	cachedKnown *known
}

// NewHistoryBridge constructs a HistoryBridge backed by c. A single bridge may be
// shared across all workers of one history round; owner and known-entity lookups
// are fetched once and reused.
func NewHistoryBridge(c *Curator) *HistoryBridge {
	return &HistoryBridge{c: c}
}

func (b *HistoryBridge) ownerAndKnown(ctx context.Context) ([]string, *known) {
	b.mu.Lock()
	if b.cachedReady {
		owner, k := b.cachedOwner, b.cachedKnown
		b.mu.Unlock()
		return owner, k
	}
	b.mu.Unlock()

	var owner []string
	var k *known
	if b.c != nil {
		owner = b.c.ownerNames(ctx)
		var k7, k7group bool
		var contacts []string
		if b.c.St != nil {
			b.c.St.Lock()
			if b.c.St.S != nil {
				k7 = entry.On(b.c.St.S.Switches, entry.K7WorldFacts)
				k7group = entry.On(b.c.St.S.Switches, entry.K7GroupByProject)
				for _, ct := range b.c.St.S.Contacts {
					if ct.Manual != "removed" {
						contacts = append(contacts, strings.TrimPrefix(ct.Person, "person:"))
					}
				}
				slices.Sort(contacts)
			}
			b.c.St.Unlock()
		}
		k = b.c.fetchKnownEntities(ctx, k7, k7group, contacts)
	}
	if k == nil {
		k = &known{
			people:   map[string]string{},
			projects: map[string]string{},
			byName:   map[string][]string{},
		}
	}

	b.mu.Lock()
	if !b.cachedReady {
		b.cachedOwner = owner
		b.cachedKnown = k
		b.cachedReady = true
	}
	owner, k = b.cachedOwner, b.cachedKnown
	b.mu.Unlock()
	return owner, k
}

type historyComposite struct {
	u         *Unit
	d         triage.Decision
	lineDay   map[int]string
	lineOrigN map[int]int
	prov      *schema.Provenance
}

func normalizeHistoryChatRef(chat string) (id, ref string) {
	c := strings.TrimSpace(chat)
	if strings.HasPrefix(c, "chats/") {
		return strings.TrimPrefix(c, "chats/"), c
	}
	if strings.HasPrefix(c, "recordings/") {
		return strings.TrimPrefix(c, "recordings/"), c
	}
	return c, "chats/" + c
}

func (b *HistoryBridge) buildComposite(ctx context.Context, chat string, chatMeta history.KBMeta, days []history.BatchDayInput, privacy history.InputPrivacy) historyComposite {
	chatID, ref := normalizeHistoryChatRef(chat)
	meta := kbsrc.Meta{
		ID:     chatMeta.ID,
		Name:   chatMeta.Name,
		Kind:   chatMeta.Kind,
		Source: chatMeta.Source,
		LastAt: chatMeta.LastAt,
	}
	// Only fall back to reading chats/<id> when caller did not supply ChatMeta (direct
	// unit tests or offline replay) and the source is not a recording.
	if meta.Kind == "" && meta.Name == "" && !history.IsRecordingChat(chat) && b.c != nil && b.c.Src != nil && chatID != "" {
		if detail, err := b.c.Src.Get(ctx, "chats", chatID); err == nil {
			meta = kbsrc.DecodeMeta(detail)
		}
	}
	if meta.ID == "" {
		meta.ID = chatID
	}
	if meta.Source == "" && len(days) > 0 {
		meta.Source = days[0].Item.Source
	}
	// Fail closed on empty or unrecognized chat kinds (recordings/ stays "recording",
	// canonical "dm" stays "dm", everything else normalizes to "group").
	meta.Kind = history.NormalizeHistoryChatKind(chat, meta.Kind)

	multiDay := len(days) > 1
	lines := make([]norm.Line, 0)
	shown := make(map[int]bool)
	lineDay := make(map[int]string)
	lineOrigN := make(map[int]int)
	compN := 0
	firstDay := ""
	for _, bd := range days {
		if firstDay == "" {
			firstDay = bd.Item.Day
		}
		for _, m := range bd.Day.Messages {
			compN++
			l := voice.Relabel(norm.Parse(m.N, m.Text))
			l.N = compN
			if multiDay {
				if strings.TrimSpace(l.Time) != "" {
					l.Time = bd.Item.Day + " " + l.Time
				} else {
					l.Time = bd.Item.Day
				}
			}
			lines = append(lines, l)
			shown[compN] = true
			lineDay[compN] = bd.Item.Day
			lineOrigN[compN] = m.N
		}
	}

	entity := "chats"
	if history.IsRecordingChat(chat) {
		entity = "recordings"
	}
	u := &Unit{
		Ref:    ref,
		Entity: entity,
		Meta:   meta,
		Day:    firstDay,
		Lines:  lines,
	}
	if b.c != nil {
		b.c.attribute(ctx, u)
	}

	// Structural tier: only canonical "dm" and "recording" default to TierOwn.
	// Groups (including empty/unknown kinds normalized fail-closed to "group") stay
	// TierBackground unless at least one line resolves to WhoSelf + RoleUser.
	tier := triage.TierBackground
	switch u.Meta.Kind {
	case "dm", "recording":
		tier = triage.TierOwn
	case "group":
		for _, l := range u.Lines {
			if !shown[l.N] {
				continue
			}
			if u.Who[l.N] == entry.WhoSelf && voice.Role(l, u.Meta.Kind) == voice.RoleUser {
				tier = triage.TierEngaged
				break
			}
		}
	}

	// Derive shared provenance block identically to live daily digestion.
	var prov *schema.Provenance
	if b.c != nil && b.c.St != nil {
		b.c.St.Lock()
		prov = unitProvenance(u, b.c.St.S)
		b.c.St.Unlock()
	} else {
		prov = provenance.Derive(provenance.Input{
			Ref:       u.Ref,
			Kind:      u.Meta.Kind,
			Name:      u.Meta.Name,
			Space:     u.Meta.Space,
			Workspace: provenance.TagValue(u.Meta.Tags, "workspace:"),
			Tags:      u.Meta.Tags,
		})
	}
	// Apply privacy chat-identity redaction if configured.
	if len(privacy.Keywords) > 0 && triage.PrivateLine(u.Ref, privacy.Keywords) {
		u.Meta.Name = ""
	}

	return historyComposite{
		u:         u,
		d:         triage.Decision{Action: triage.Include, Tier: tier, Shown: shown},
		lineDay:   lineDay,
		lineOrigN: lineOrigN,
		prov:      prov,
	}
}

// ValidateRawAnswer checks whether raw is a parseable daily JSON answer (allowing
// optional markdown code fences for backward compatibility with older archives).
func (b *HistoryBridge) ValidateRawAnswer(raw string) error {
	_, err := parseDailyOutput([]byte(extractBalancedDailyJSON(raw)))
	return err
}

// ExtractBatch executes the single shared daily extraction pipeline over 1..m
// consecutive days of one chat. For multi-day batches (len > 1), a call or parse
// failure is returned immediately so the executor can bisect at date boundaries;
// for single-day batches (len == 1), unreadable replies fall back to bounded
// line-level model.SplitOn before skipping with SkipReasonUnreadableExhausted.
func (b *HistoryBridge) ExtractBatch(ctx context.Context, req history.BatchExtractRequest) (*history.BatchExtractResult, error) {
	if b == nil || b.c == nil {
		return nil, errors.New("curate: history bridge requires a Curator")
	}
	if req.Call == nil {
		return nil, errors.New("curate: history bridge requires a Call function")
	}
	if len(req.Days) == 0 {
		return &history.BatchExtractResult{}, nil
	}

	lang := strings.TrimSpace(req.Language)
	if lang == "" {
		lang = b.c.language()
	}
	owner, k := b.ownerAndKnown(ctx)
	comp := b.buildComposite(ctx, req.Chat, req.ChatMeta, req.Days, req.Privacy)

	cfg := b.c.Config()
	cfg.Graph = false
	if len(req.Privacy.Keywords) > 0 {
		merged := append([]string(nil), cfg.PrivateKeywords...)
		for _, kw := range req.Privacy.Keywords {
			if !slices.Contains(merged, kw) {
				merged = append(merged, kw)
			}
		}
		cfg.PrivateKeywords = merged
	}
	snap := digestReqSnapshot{
		cfg:        cfg,
		lang:       lang,
		provenance: comp.prov,
	}

	parts := dailyParts(comp.u, comp.d)
	res := &history.BatchExtractResult{}
	seenEntryKey := map[string]bool{}
	multiCall := req.Multiple || len(parts) > 1
	singleDay := len(req.Days) == 1
	maxSplitDepth := req.MaxLineSplitDepth
	if maxSplitDepth <= 0 {
		maxSplitDepth = maxRefusalDepth
	}

	callPart := func(pd triage.Decision) (string, error) {
		mr, _ := buildDigestRequest(snap, comp.u, pd, owner, k)
		creq := history.ContractRequest{
			Step:      "daily",
			System:    mr.System,
			UserJSON:  mr.User,
			Schema:    mr.Schema,
			MaxTokens: mr.MaxTokens,
			Multiple:  multiCall,
			Chat:      req.Chat,
			Day:       comp.u.Day,
		}
		res.ModelCalls++
		raw, err := req.Call(ctx, creq)
		if err != nil {
			return "", err
		}
		if _, perr := parseDailyOutput([]byte(extractBalancedDailyJSON(raw))); perr != nil {
			return "", &model.UnreadableOutputError{Message: perr.Error()}
		}
		return raw, nil
	}

	appendProjected := func(partName string, pd triage.Decision, raw string) error {
		entries, obsCount, factCount, nonReal, err := b.projectAnswerLocked(comp, pd.Shown, owner, k, lang, raw, schema.DailyPrompt, req.NowRFC)
		if err != nil {
			return err
		}
		res.Parts = append(res.Parts, history.BatchPartOutput{
			Part:       partName,
			Prompt:     schema.DailyPrompt,
			Text:       raw,
			Provenance: comp.prov,
		})
		res.Observations += obsCount
		res.Facts += factCount
		res.NonRealFiltered += nonReal
		for _, e := range entries {
			if !seenEntryKey[e.ID] {
				seenEntryKey[e.ID] = true
				res.Entries = append(res.Entries, e)
			}
		}
		return nil
	}

	var (
		anyRefused           bool
		anyUnreadableSkipped bool
		anyInputSkipped      bool
		inputAbortErr        error
	)
	for _, pt := range parts {
		if !singleDay {
			raw, err := callPart(pt.d)
			if err != nil {
				return res, err
			}
			if err := appendProjected(pt.part, pt.d, raw); err != nil {
				return res, err
			}
			continue
		}

		// Single-day batch: run bounded line-level SplitOn on content-isolatable
		// errors (refused / unreadable / input_rejected). Never return early inside
		// the parts loop: finish all dailyParts and classify once in classifyUnitExtraction.
		lines := shownLines(pt.d)
		first := true
		_, splitErr := model.SplitOn(lines, model.SplitPolicy{MinBatch: minRefusedBatch, MaxDepth: maxSplitDepth}, func(ns []int) error {
			pd := pt.d
			partName := pt.part
			if first {
				first = false
			} else {
				pd.Shown = make(map[int]bool, len(ns))
				for _, n := range ns {
					pd.Shown[n] = true
				}
				partName = formatLinePartRange(ns)
			}
			raw, err := callPart(pd)
			if err != nil {
				return err
			}
			return appendProjected(partName, pd, raw)
		}, func(ns []int, cause string, outcome model.SplitOutcome, causeErr error) {
			if outcome != model.SplitOutcomeSkipped {
				return
			}
			if cause == model.SplitCauseInput {
				// InputError (HTTP 400/413/422 or invalid_params) may indicate a broken
				// gateway or bad config: only record a skip when another call in this round
				// has already succeeded (either earlier in this round or another part of this day).
				roundOK := len(res.Parts) > 0 || (req.RoundHasSuccess != nil && req.RoundHasSuccess())
				if !roundOK {
					if inputAbortErr == nil {
						inputAbortErr = causeErr
					}
					return
				}
				anyInputSkipped = true
			} else if cause == model.SplitCauseUnreadable {
				anyUnreadableSkipped = true
			} else {
				anyRefused = true
			}
			if rng, ok := skippedOrigLineRange(ns, comp.lineOrigN, cause); ok {
				res.SkippedRanges = append(res.SkippedRanges, rng)
			}
		})
		if splitErr != nil {
			return res, splitErr
		}
		if inputAbortErr != nil && len(res.Parts) == 0 && (req.RoundHasSuccess == nil || !req.RoundHasSuccess()) {
			return res, inputAbortErr
		}
	}
	return classifyUnitExtraction(res, anyRefused, anyUnreadableSkipped, anyInputSkipped, inputAbortErr)
}

// classifyUnitExtraction is the single post-loop classifier for a unit's dailyParts.
// Every part runs to completion before deciding complete, partial, refused, unreadable,
// or aborting on an unconfirmed InputError.
func classifyUnitExtraction(res *history.BatchExtractResult, anyRefused, anyUnreadable, anyInput bool, inputAbortErr error) (*history.BatchExtractResult, error) {
	if len(res.Parts) > 0 {
		// At least one part succeeded; any skipped ranges stay attached so the executor
		// commits the succeeded parts and records OutcomePartial.
		return res, nil
	}
	if inputAbortErr != nil {
		return res, inputAbortErr
	}
	if anyRefused {
		res.Refused = true
		res.SkipReason = "model_refused"
		return res, nil
	}
	if anyUnreadable {
		res.UnreadableExhausted = true
		res.SkipReason = history.SkipReasonUnreadableExhausted
		return res, nil
	}
	if anyInput {
		res.InputRejected = true
		res.SkipReason = history.SkipReasonUnreadableExhausted
		return res, nil
	}
	return res, nil
}

// ReplayBatch re-verifies and re-projects archived raw answers against KB days with
// zero model calls, using the exact same daily verification and projection core as
// ExtractBatch.
func (b *HistoryBridge) ReplayBatch(ctx context.Context, req history.BatchReplayRequest) (*history.BatchExtractResult, error) {
	if b == nil || b.c == nil {
		return nil, errors.New("curate: history bridge requires a Curator")
	}
	lang := strings.TrimSpace(req.Language)
	if lang == "" {
		lang = b.c.language()
	}
	owner, k := b.ownerAndKnown(ctx)
	comp := b.buildComposite(ctx, req.Chat, req.ChatMeta, req.Days, req.Privacy)

	res := &history.BatchExtractResult{}
	seenID := map[string]bool{}
	for _, part := range req.Parts {
		entries, obsCount, factCount, nonReal, err := b.projectAnswerLocked(comp, comp.d.Shown, owner, k, lang, part.Text, part.Prompt, req.NowRFC)
		if err != nil {
			return nil, err
		}
		res.Parts = append(res.Parts, part)
		res.Observations += obsCount
		res.Facts += factCount
		res.NonRealFiltered += nonReal
		for _, e := range entries {
			if !seenID[e.ID] {
				seenID[e.ID] = true
				res.Entries = append(res.Entries, e)
			}
		}
	}
	return res, nil
}

func (b *HistoryBridge) projectAnswerLocked(comp historyComposite, shown map[int]bool, owner []string, k *known, lang, rawText, promptVersion, nowRFC string) ([]*entry.Entry, int, int, int, error) {
	if b.c != nil && b.c.St != nil {
		b.c.St.Lock()
		defer b.c.St.Unlock()
	}
	return b.projectAnswer(comp, shown, owner, k, lang, rawText, promptVersion, nowRFC)
}

func (b *HistoryBridge) projectAnswer(comp historyComposite, shown map[int]bool, owner []string, k *known, lang, rawText, promptVersion, nowRFC string) ([]*entry.Entry, int, int, int, error) {
	jsonText := extractBalancedDailyJSON(rawText)
	out, err := parseDailyOutput([]byte(jsonText))
	if err != nil {
		return nil, 0, 0, 0, err
	}
	u := comp.u
	w := b.c.window(u, shown, owner)
	w.LineDay = comp.lineDay
	w.LineOrigN = comp.lineOrigN
	if k != nil {
		for _, p := range u.Meta.People {
			if name := k.people[p]; name != "" {
				w.Names = append(w.Names, name)
			}
		}
	}

	tier := comp.d.Tier
	effectivePrompt := strings.TrimSpace(promptVersion)
	v2 := parseExtractV2Observations(jsonText, len(out.Observations))

	var projected []*entry.Entry
	factsKept := 0
	// 1. Facts -> World entries (exact daily verification + gates, no Digest/keepItem side effects).
	if tier != triage.TierBackground {
		for _, it := range out.Facts {
			ev, rej, flags := w.Item(it)
			var sens []string
			if rej == "" {
				rej, sens = factGateWithLang(it, owner, lang)
			}
			if rej == "" {
				rej = recordingFactAboutOwnerGateWithKnown(u, k, it, ev, owner)
			}
			if rej == "" {
				sens = ensureFinancePayloadCategory(it, sens)
			}
			if rej == "" {
				gateCtx := itemGateContext{sensitive: sens}
				if slices.Contains(schema.WorldKinds, it.Kind) &&
					(tier == "" || tier == triage.TierOwn || tier == triage.TierEngaged) && aboutKnown(k, it.About) {
					rej = worldGateWithOptions(w, it, ev, k, false, gateCtx)
				} else {
					rej = itemGateWithOptions(w, store.Fact, it, ev, k, false, gateCtx)
				}
			}
			if rej == "" && schema.DailyAtLeast(effectivePrompt, 8) {
				rej = factCheck(it)
			}
			if rej == "" {
				ev, rej = w.Supply(it.Claim, ev)
			}
			if rej != "" {
				continue
			}
			for i := range ev {
				ev[i].Quote = verify.Redact(ev[i].Quote)
			}
			evKept := factEvidence(ev, false)
			we := b.c.worldEntry(u, k, w, it, evKept, flags, sens)
			stampHistoryEntry(we, effectivePrompt, it.When, nowRFC)
			projected = append(projected, we)
			factsKept++
		}
	}

	// 2. Observations -> Entries (exact daily checkObservation + v2 envelope +
	// single primary domain unification & quote-event twin dedup, mirroring ingestObservations).
	nonReal := 0
	checked := make([]observation, len(out.Observations))
	origDomain := make([]string, len(out.Observations))
	eventCands := map[string][]*entry.Entry{}
	st := b.c.state()
	for i, o := range out.Observations {
		var nv extractObsNorm
		if i < len(v2) {
			nv = v2[i]
		}
		if nv.NonReal {
			nonReal++
			continue
		}
		r := b.c.checkObservation(w, u, k, tier, o)
		if r.rej != "" || r.e == nil {
			continue
		}
		co := o
		co.Text = r.e.Text
		co.Choice = r.e.Choice
		co.TaskHint, co.ExitCriteria = r.e.TaskHint, r.e.ExitCriteria
		co.Steps, co.AntiPatterns = slices.Clone(r.e.Steps), slices.Clone(r.e.AntiPatterns)
		if rej := wordingCheck(obsFields(&co), lang, owner); rej != "" {
			continue
		}
		applyExtractV2(r.e, nv)
		r.e.ScopeDefaulted = scopeDefaultedAtBirth(effectivePrompt, o.Scope, r.e.Scopes)
		checked[i] = r
		origDomain[i] = r.e.Domain
		for _, ek := range entryQuoteEventKeys(st, r.e) {
			eventCands[ek] = append(eventCands[ek], r.e)
		}
	}

	// Enforce single primary domain per (day, ref, norm.Q(quote)) across existing
	// state (every day covered by the composite batch) and this batch.
	primaryByEvent := map[string]string{}
	seenDays := map[string]bool{}
	for _, day := range comp.lineDay {
		if day == "" || seenDays[day] {
			continue
		}
		seenDays[day] = true
		for ek, pd := range existingPrimaryDomainsForUnit(st, day, u.Ref) {
			primaryByEvent[ek] = pd
		}
	}
	if len(seenDays) == 0 && u.Day != "" {
		primaryByEvent = existingPrimaryDomainsForUnit(st, u.Day, u.Ref)
	}
	eventConflicted := map[string]bool{}
	for ek, cands := range eventCands {
		seenDom := map[string]bool{}
		for _, cand := range cands {
			seenDom[cand.Domain] = true
		}
		if prev, exists := primaryByEvent[ek]; exists {
			seenDom[prev] = true
		} else {
			primaryByEvent[ek] = resolvePrimaryDomainForEvent(u, cands)
		}
		if len(seenDom) >= 2 {
			eventConflicted[ek] = true
		}
	}

	keptByEvent := map[string][]*entry.Entry{}
	for i := range out.Observations {
		r := checked[i]
		if r.rej != "" || r.e == nil {
			continue
		}
		eks := entryQuoteEventKeys(st, r.e)
		conflicted := false
		for _, ek := range eks {
			if pd := primaryByEvent[ek]; pd != "" && r.e.Domain != pd {
				r.e.Domain = pd
			}
			if eventConflicted[ek] {
				conflicted = true
			}
		}
		dup := false
		for _, ek := range eks {
			for _, prev := range keptByEvent[ek] {
				if sameQuoteEventTwin(prev, r.e, conflicted || origDomain[i] != prev.Domain) {
					dup = true
					break
				}
			}
			if dup {
				break
			}
		}
		if dup {
			continue
		}
		for _, ek := range eks {
			keptByEvent[ek] = append(keptByEvent[ek], r.e)
		}
		stampHistoryEntry(r.e, effectivePrompt, "", nowRFC)
		projected = append(projected, r.e)
	}
	return projected, len(out.Observations), factsKept, nonReal, nil
}

func skippedOrigLineRange(ns []int, lineOrigN map[int]int, cause string) (history.SkippedLineRange, bool) {
	if len(ns) == 0 {
		return history.SkippedLineRange{}, false
	}
	minOrig, maxOrig := 0, 0
	for _, n := range ns {
		orig := n
		if lineOrigN != nil {
			if mapped := lineOrigN[n]; mapped > 0 {
				orig = mapped
			}
		}
		if minOrig == 0 || orig < minOrig {
			minOrig = orig
		}
		if orig > maxOrig {
			maxOrig = orig
		}
	}
	return history.SkippedLineRange{Start: minOrig, End: maxOrig, Cause: cause}, true
}

func historyOriginVersion(promptVersion string) string {
	p := strings.TrimSpace(promptVersion)
	if p == "" {
		return schema.Ruleset + "+history-h3"
	}
	return p + "@" + schema.Ruleset + "+history-h3"
}

// stampHistoryEntry normalizes a freshly constructed history entry before Observe:
// every evidence row carries EraHistory (with original per-day Day and N already
// remapped by entryEvidenceWith), Status=Candidate, Count=0, deterministic First/Last
// from evidence days, ValidTime for World facts, and content-addressed EntryID.
func stampHistoryEntry(e *entry.Entry, promptVersion, itemWhen, nowRFC string) {
	if e == nil {
		return
	}
	minDay, maxDay := "", ""
	for i := range e.Evidence {
		e.Evidence[i].Era = entry.EraHistory
		d := strings.TrimSpace(e.Evidence[i].Day)
		if d != "" {
			if minDay == "" || d < minDay {
				minDay = d
			}
			if maxDay == "" || d > maxDay {
				maxDay = d
			}
		}
	}
	if e.Grain == "" {
		e.Grain = entry.Action
	}
	e.ID = EntryID(e.Facet, e.Grain, e.Text, e.Person)
	e.Status = entry.Candidate
	e.Count = 0
	e.Origin = entry.Behavior
	e.OriginVersion = historyOriginVersion(promptVersion)
	e.First = minDay
	e.Last = maxDay
	e.Updated = nowRFC
	if e.Facet == entry.World && e.Vt == nil {
		if w := strings.TrimSpace(itemWhen); w != "" {
			e.Vt = &entry.ValidTime{F: w, P: "day", B: "event"}
		} else if minDay != "" {
			e.Vt = &entry.ValidTime{F: minDay, P: "day", B: "observed"}
		}
	}
}

func formatLinePartRange(ns []int) string {
	if len(ns) == 0 {
		return ""
	}
	cp := append([]int(nil), ns...)
	sort.Ints(cp)
	return strconv.Itoa(cp[0]) + "-" + strconv.Itoa(cp[len(cp)-1])
}

// extractBalancedDailyJSON strips an optional markdown code fence and extracts the
// outermost balanced JSON object so archived answers wrapped in ```json fences remain
// readable by parseDailyOutput.
func extractBalancedDailyJSON(raw string) string {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "```") {
		if nl := strings.IndexByte(s, '\n'); nl >= 0 {
			s = strings.TrimSpace(s[nl+1:])
		}
		if strings.HasSuffix(s, "```") {
			s = strings.TrimSpace(s[:len(s)-3])
		}
	}
	start := strings.IndexByte(s, '{')
	if start < 0 {
		return strings.TrimSpace(raw)
	}
	depth := 0
	inString := false
	escaped := false
	for i := start; i < len(s); i++ {
		c := s[i]
		if inString {
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return s[start : i+1]
			}
		}
	}
	end := strings.LastIndexByte(s, '}')
	if end > start {
		return s[start : end+1]
	}
	return strings.TrimSpace(raw)
}
