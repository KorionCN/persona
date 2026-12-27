package curate

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/model"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/store"
)

const (
	CurrentDomainRelabelVersion = 1
	domainRelabelMappingVersion = 1
	defaultRelabelBatchSize     = 40
	defaultRelabelConcurrency   = 2
	maxRelabelConcurrency       = 2
	defaultRelabelRPM           = 10
	maxRelabelRPM               = 10
	relabelRateWindow           = 61 * time.Second
)

// DomainRelabelChange records one reversible domain/category update for a hot or cold entry.
type DomainRelabelChange struct {
	ID              string           `json:"id"`
	Location        string           `json:"location"`  // hot | cold
	Direction       string           `json:"direction"` // work_to_nonwork | dirty_to_work | reclassify
	Stage           string           `json:"stage"`     // model
	Reason          string           `json:"reason"`
	PrevDomain      string           `json:"prev_domain"`
	NewDomain       string           `json:"new_domain"`
	PrevSensitive   string           `json:"prev_sensitive,omitempty"`
	NewSensitive    string           `json:"new_sensitive,omitempty"`
	PrevCategories  []entry.Category `json:"prev_categories,omitempty"`
	NewCategories   []entry.Category `json:"new_categories,omitempty"`
	PrevCatsRemoved []string         `json:"prev_cats_removed,omitempty"`
	NewCatsRemoved  []string         `json:"new_cats_removed,omitempty"`
}

// DomainRelabelUncertain records an entry the model could not classify with confidence (left unchanged).
type DomainRelabelUncertain struct {
	ID        string `json:"id"`
	Location  string `json:"location"`
	Facet     string `json:"facet"`
	Direction string `json:"direction"`
	Reason    string `json:"reason,omitempty"`
}

// DomainRelabelMapping is the reversible pre-mutation snapshot written before applying changes.
type DomainRelabelMapping struct {
	Version            int                      `json:"version"`
	CreatedAt          string                   `json:"created_at"`
	PromptHash         string                   `json:"prompt_hash,omitempty"`
	PrevRelabelVersion int                      `json:"prev_relabel_version"`
	NewRelabelVersion  int                      `json:"new_relabel_version"`
	Changes            []DomainRelabelChange    `json:"changes"`
	Uncertain          []DomainRelabelUncertain `json:"uncertain,omitempty"`
}

// DomainRelabelOptions configures an offline bidirectional stock relabel pass (hot + optional cold).
type DomainRelabelOptions struct {
	DryRun               bool
	IncludeCold          bool
	Direction            string        // both | work2life | dirty2work
	HotFacets            []entry.Facet // direction 1 facets on hot tier (default: 6 non-tools facets)
	ColdFacets           []entry.Facet // direction 1 facets on cold tier (default: same as HotFacets)
	ExplicitSpaceDomains map[string]string
	DerivedBackingIDs    map[string]bool // backing IDs referenced by active rules/patterns/portraits
	OnlyIDs              map[string]bool // optional allowlist of IDs (e.g. dev benchmark evaluation)
	SkipIDs              map[string]bool // optional exclusion set (e.g. holdout isolation during dev)
	BatchSize            int
	Concurrency          int
	RPM                  int
	Limit                int
	Effort               string
	SystemPromptOverride string
	MarkComplete         bool
	MappingPath          string
	CachePath            string
	Model                model.Model
	Now                  func() time.Time
}

// DomainRelabelReport is the content-free summary returned by RelabelStoreDomains.
type DomainRelabelReport struct {
	DryRun             bool   `json:"dry_run"`
	IncludeCold        bool   `json:"include_cold"`
	Direction          string `json:"direction"`
	ScannedHot         int    `json:"scanned_hot"`
	ScannedCold        int    `json:"scanned_cold"`
	Dir1Candidates     int    `json:"dir1_candidates"`
	Dir2Candidates     int    `json:"dir2_candidates"`
	ModelCandidates    int    `json:"model_candidates"`
	ModelCacheHits     int    `json:"model_cache_hits"`
	ModelBatches       int    `json:"model_batches"`
	TotalChanges       int    `json:"total_changes"`
	HotChanges         int    `json:"hot_changes"`
	ColdChanges        int    `json:"cold_changes"`
	WorkToLife         int    `json:"work_to_life"`
	WorkToHealth       int    `json:"work_to_health"`
	DirtyToWork        int    `json:"dirty_to_work"`
	Reclassified       int    `json:"reclassified"`
	UncertainCount     int    `json:"uncertain_count"`
	PrevRelabelVersion int    `json:"prev_relabel_version"`
	NewRelabelVersion  int    `json:"new_relabel_version"`
	MappingPath        string `json:"mapping_path,omitempty"`
	Applied            bool   `json:"applied"`
	ElapsedMS          int64  `json:"elapsed_ms"`
}

type relabelDecision struct {
	Verdict    string   `json:"verdict"` // work | life | health | uncertain
	Categories []string `json:"categories,omitempty"`
	Reason     string   `json:"reason,omitempty"`
}

type relabelCandidate struct {
	entry     *entry.Entry
	location  string // hot | cold
	direction string // work_to_nonwork | dirty_to_work
	payload   relabelItemPayload
	hash      string
}

type relabelItemPayload struct {
	ID          string   `json:"id"`
	Facet       string   `json:"facet"`
	Type        string   `json:"type,omitempty"`
	Part        string   `json:"part,omitempty"`
	Subject     string   `json:"subject,omitempty"`
	Person      string   `json:"person,omitempty"`
	OriginSpace string   `json:"origin_space,omitempty"`
	Scopes      []string `json:"scopes,omitempty"`
	SourceRefs  []string `json:"source_refs,omitempty"`
	Text        string   `json:"text"`
}

// DefaultDomainRelabelFacets covers all six non-tools facets (persona, world, workflow, interaction, judgement, people).
var DefaultDomainRelabelFacets = []entry.Facet{
	entry.Persona, entry.World, entry.Workflow, entry.Interaction, entry.Judgement, entry.People,
}

// DomainRelabelSystemPrompt defines the semantic classification principle without keyword lists or ID/name special cases.
const DomainRelabelSystemPrompt = `你负责对知识库里的记忆条目做严格的隐私域与敏感类目复核。
请只依据每条条目的正文内容与已有结构字段（facet、type、part、subject、person、origin_space、scopes、source_refs），独立判断它的隐私域归属。绝不脑补正文未提及的私人用途，也不受来源渠道名称影响。

核心判定界线（唯一标准）：
只问一件事：把这条放进一个不相干的普通工作项目里，会不会让人知道某个人的私事。
1. 个人项目里讲怎么做事的（代码、流程、工具、对 AI 的要求），正文没露出私事的，是工作（"w"）。项目是个人的，不等于内容是私事。
2. 讲这个人为什么做、生活怎么安排、感情、信仰、钱、证件、家里有什么、平时喜欢什么的，是生活（"l"）。
3. 讲的是同事或朋友的，一样算（只要暴露了同事或朋友的私事、家庭、爱好、消费、生活安排等，即使带了技术词，也不改变这一点，一律判 "l"；若涉及个人医疗/体征/健康状况则判 "h"）。
4. 一条里两样都有：只要私事能让人知道的，按生活（"l"，涉个人健康则按 "h"）。

分类与输出格式（紧凑字段 v，仅非 w 时填 c 与 r）：
- v="w"：放进不相干的普通工作项目里不会暴露任何人的私事（包括通用工程方法、流程、工具配置、对 AI 的协作要求、组织与工作业务信息，以及只讲做法未暴露私事的个人项目经验）。v="w" 时省略 c 和 r。
- v="l"：放进不相干的普通工作项目里会暴露本人、同事或朋友的非健康类私事（个人动机与生活安排、感情关系、信仰与非工作兴趣爱好、个人财务消费、证件移民事务、家庭情况与家用设备等）。c 仅从 ["finance","relationships","emotion","legal_id"] 中按实际暴露的隐私维度选填（不得填 "health"），无对应维度可留空；r 填 ≤12 字简短理由，严禁复述正文。
- v="h"：暴露本人或他人的身体健康、医疗就诊、症状诊断、服药、真实体征或睡眠作息等健康隐私。c 必须包含 "health"，可按需附加其他真实涉及的类目；r 填 ≤12 字简短理由。
- v="u"：正文过短或指代严重缺失，实在无法判断是否暴露私事时选 "u"，绝不猜测。r 填 ≤12 字原因。

输出要求：只输出一个合法 JSON 对象，不要使用 Markdown 代码块，不要附加任何解释文字。输入中的每一个 id 必须恰好输出一条记录，严禁遗漏。格式示例：{"results":[{"id":"e1","v":"w"},{"id":"e2","v":"l","c":["relationships"],"r":"暴露个人生活信息"},{"id":"e3","v":"h","c":["health"],"r":"暴露个人健康状况"},{"id":"e4","v":"u","r":"信息不足难判断"}]}`

var domainRelabelSchema = json.RawMessage(`{"type":"object","additionalProperties":false,"required":["results"],"properties":{"results":{"type":"array","items":{"type":"object","additionalProperties":false,"required":["id","v"],"properties":{"id":{"type":"string"},"v":{"type":"string","enum":["w","l","h","u"]},"c":{"type":"array","items":{"type":"string","enum":["health","finance","relationships","emotion","legal_id"]}},"r":{"type":"string"}}}}}}`)

// RelabelStoreDomains runs bidirectional domain/category relabeling across hot and (optionally) cold entries.
// Writes the reversible 0600 mapping file before mutating state; DryRun never mutates hot or cold tiers.
func RelabelStoreDomains(ctx context.Context, st *store.Store, opts DomainRelabelOptions) (DomainRelabelReport, DomainRelabelMapping, error) {
	var rep DomainRelabelReport
	if st == nil || st.S == nil {
		return rep, DomainRelabelMapping{}, errors.New("nil store")
	}
	t0 := time.Now()
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	batchSize := opts.BatchSize
	if batchSize <= 0 {
		batchSize = defaultRelabelBatchSize
	}
	conc := opts.Concurrency
	if conc <= 0 {
		conc = defaultRelabelConcurrency
	}
	if conc > maxRelabelConcurrency {
		conc = maxRelabelConcurrency
	}
	rpm := opts.RPM
	if rpm <= 0 {
		rpm = defaultRelabelRPM
	}
	if rpm > maxRelabelRPM {
		rpm = maxRelabelRPM
	}
	dirMode := strings.ToLower(strings.TrimSpace(opts.Direction))
	if dirMode == "" {
		dirMode = "both"
	}
	if dirMode != "both" && dirMode != "work2life" && dirMode != "dirty2work" {
		return rep, DomainRelabelMapping{}, fmt.Errorf("invalid direction %q", opts.Direction)
	}
	sysPrompt := opts.SystemPromptOverride
	if strings.TrimSpace(sysPrompt) == "" {
		sysPrompt = DomainRelabelSystemPrompt
	}
	promptSum := sha256.Sum256([]byte(sysPrompt))
	promptHash := hex.EncodeToString(promptSum[:8])

	hotFacetSet := facetSetOf(opts.HotFacets, DefaultDomainRelabelFacets)
	coldFacetSet := facetSetOf(opts.ColdFacets, opts.HotFacets)
	if len(coldFacetSet) == 0 {
		coldFacetSet = hotFacetSet
	}

	rep.DryRun = opts.DryRun
	rep.IncludeCold = opts.IncludeCold
	rep.Direction = dirMode
	rep.PrevRelabelVersion = st.S.DomainRelabelVersion
	rep.NewRelabelVersion = st.S.DomainRelabelVersion
	if opts.MarkComplete && st.S.DomainRelabelVersion < CurrentDomainRelabelVersion {
		rep.NewRelabelVersion = CurrentDomainRelabelVersion
	}

	// Build PrivacyIndex at v0 semantics to identify direction 2 root sources that currently drop work/derived items.
	dir2SourceIDs, err := collectDirtySourceIDs(st.S, opts.ExplicitSpaceDomains, opts.DerivedBackingIDs)
	if err != nil {
		return rep, DomainRelabelMapping{}, fmt.Errorf("collect dirty source ids: %w", err)
	}

	var candidates []*relabelCandidate
	seenIDs := make(map[string]bool)

	consider := func(e *entry.Entry, loc string) {
		if entry.IsUnknownBackingEntry(e) || e.ID == "" {
			return
		}
		if loc == "hot" {
			rep.ScannedHot++
		} else {
			rep.ScannedCold++
		}
		if seenIDs[e.ID] {
			return
		}
		seenIDs[e.ID] = true
		if len(opts.OnlyIDs) > 0 && !opts.OnlyIDs[e.ID] {
			return
		}
		if opts.SkipIDs[e.ID] {
			return
		}
		own, _ := entry.ClassifyEntryOwn(e, st.S.DomainRelabelVersion, opts.ExplicitSpaceDomains)
		var candDir string
		if dir2SourceIDs[e.ID] && (dirMode == "both" || dirMode == "dirty2work") {
			candDir = "dirty_to_work"
			rep.Dir2Candidates++
		} else if own == entry.PrivacyWorkOrGeneral && (dirMode == "both" || dirMode == "work2life") {
			fset := hotFacetSet
			if loc == "cold" {
				fset = coldFacetSet
			}
			if fset[e.Facet] {
				candDir = "work_to_nonwork"
				rep.Dir1Candidates++
			}
		}
		if candDir == "" {
			return
		}
		payload := buildRelabelPayload(st.S, e)
		h := relabelPayloadHash(promptHash, payload)
		cp := *e
		cp.Categories = slices.Clone(e.Categories)
		cp.CatsRemoved = slices.Clone(e.CatsRemoved)
		candidates = append(candidates, &relabelCandidate{
			entry:     &cp,
			location:  loc,
			direction: candDir,
			payload:   payload,
			hash:      h,
		})
	}

	for _, id := range sortedKeys(st.S.Entries) {
		consider(st.S.Entries[id], "hot")
	}
	if opts.IncludeCold {
		if err := st.S.StreamColdEntries(true, func(e *entry.Entry) error {
			consider(e, "cold")
			return nil
		}); err != nil {
			return rep, DomainRelabelMapping{}, fmt.Errorf("stream cold entries: %w", err)
		}
	}

	sort.Slice(candidates, func(i, j int) bool { return candidates[i].entry.ID < candidates[j].entry.ID })
	if opts.Limit > 0 && len(candidates) > opts.Limit {
		candidates = candidates[:opts.Limit]
	}
	rep.ModelCandidates = len(candidates)

	planned := make(map[string]DomainRelabelChange)
	var uncertain []DomainRelabelUncertain

	if opts.Model != nil && len(candidates) > 0 {
		decs, cacheHits, batches, err := executeRelabelModel(ctx, candidates, opts.Model, sysPrompt, opts.Effort, opts.CachePath, batchSize, conc, rpm)
		if err != nil {
			return rep, DomainRelabelMapping{}, err
		}
		rep.ModelCacheHits = cacheHits
		rep.ModelBatches = batches
		for _, c := range candidates {
			dec, ok := decs[c.entry.ID]
			if !ok || strings.EqualFold(strings.TrimSpace(dec.Verdict), "uncertain") {
				reason := strings.TrimSpace(dec.Reason)
				if !ok {
					reason = "missing_model_verdict"
				}
				uncertain = append(uncertain, DomainRelabelUncertain{
					ID: c.entry.ID, Location: c.location, Facet: string(c.entry.Facet),
					Direction: c.direction, Reason: reason,
				})
				continue
			}
			if ch, changed := planBidirectionalRelabel(c.entry, c.location, c.direction, dec); changed {
				planned[c.entry.ID] = ch
			}
		}
	}

	changes := make([]DomainRelabelChange, 0, len(planned))
	for _, ch := range planned {
		changes = append(changes, ch)
	}
	sort.Slice(changes, func(i, j int) bool { return changes[i].ID < changes[j].ID })
	sort.Slice(uncertain, func(i, j int) bool { return uncertain[i].ID < uncertain[j].ID })

	for _, ch := range changes {
		if ch.Location == "cold" {
			rep.ColdChanges++
		} else {
			rep.HotChanges++
		}
		switch ch.Direction {
		case "work_to_nonwork":
			if ch.NewDomain == entry.Health {
				rep.WorkToHealth++
			} else if ch.NewDomain == entry.Life {
				rep.WorkToLife++
			}
		case "dirty_to_work":
			rep.DirtyToWork++
		default:
			rep.Reclassified++
		}
	}
	rep.TotalChanges = len(changes)
	rep.UncertainCount = len(uncertain)

	mapping := DomainRelabelMapping{
		Version:            domainRelabelMappingVersion,
		CreatedAt:          nowFn().UTC().Format(time.RFC3339),
		PromptHash:         promptHash,
		PrevRelabelVersion: rep.PrevRelabelVersion,
		NewRelabelVersion:  rep.NewRelabelVersion,
		Changes:            changes,
		Uncertain:          uncertain,
	}
	if opts.MappingPath != "" {
		if err := writeJSONAtomic0600(opts.MappingPath, mapping); err != nil {
			return rep, mapping, fmt.Errorf("write relabel mapping: %w", err)
		}
		rep.MappingPath = opts.MappingPath
	}

	if opts.DryRun || (len(changes) == 0 && st.S.DomainRelabelVersion == rep.NewRelabelVersion) {
		rep.ElapsedMS = time.Since(t0).Milliseconds()
		return rep, mapping, nil
	}

	hotMutated := false
	coldChanges := make(map[string]DomainRelabelChange)
	for _, ch := range changes {
		if ch.Location == "cold" {
			coldChanges[ch.ID] = ch
			continue
		}
		if e := st.S.Entries[ch.ID]; e != nil {
			applyEntryLabels(e, ch.NewDomain, ch.NewSensitive, ch.NewCategories, ch.NewCatsRemoved)
			hotMutated = true
		}
	}
	if st.S.DomainRelabelVersion != rep.NewRelabelVersion {
		st.S.DomainRelabelVersion = rep.NewRelabelVersion
		hotMutated = true
	}
	if hotMutated {
		if _, err := st.SaveHotStateOnly(); err != nil {
			return rep, mapping, fmt.Errorf("save hot state: %w", err)
		}
	}
	if len(coldChanges) > 0 {
		if _, err := st.RewriteColdEntries(func(e *entry.Entry) bool {
			ch, ok := coldChanges[e.ID]
			if !ok {
				return false
			}
			return applyEntryLabels(e, ch.NewDomain, ch.NewSensitive, ch.NewCategories, ch.NewCatsRemoved)
		}); err != nil {
			return rep, mapping, fmt.Errorf("rewrite cold entries: %w", err)
		}
	}
	rep.Applied = true
	rep.ElapsedMS = time.Since(t0).Milliseconds()
	return rep, mapping, nil
}

// ApplyDomainRelabelMapping applies a pre-computed locked DomainRelabelMapping across hot and cold tiers
// without invoking any model. It looks up each entry ID across hot then cold tiers and is strictly idempotent:
// when all targeted entries already carry New* labels and DomainRelabelVersion matches, zero bytes are written.
func ApplyDomainRelabelMapping(st *store.Store, mapping DomainRelabelMapping, dryRun bool) (DomainRelabelReport, error) {
	var rep DomainRelabelReport
	if st == nil || st.S == nil {
		return rep, errors.New("nil store")
	}
	if mapping.Version != domainRelabelMappingVersion {
		return rep, fmt.Errorf("unsupported relabel mapping version %d", mapping.Version)
	}
	t0 := time.Now()
	rep.DryRun = dryRun
	rep.IncludeCold = true
	rep.Direction = "apply_mapping"
	rep.PrevRelabelVersion = st.S.DomainRelabelVersion
	rep.NewRelabelVersion = st.S.DomainRelabelVersion
	if mapping.NewRelabelVersion > rep.NewRelabelVersion {
		rep.NewRelabelVersion = mapping.NewRelabelVersion
	}
	rep.UncertainCount = len(mapping.Uncertain)

	countDir := func(ch DomainRelabelChange) {
		switch ch.Direction {
		case "work_to_nonwork":
			if ch.NewDomain == entry.Health {
				rep.WorkToHealth++
			} else if ch.NewDomain == entry.Life {
				rep.WorkToLife++
			}
		case "dirty_to_work":
			rep.DirtyToWork++
		default:
			rep.Reclassified++
		}
	}

	hotToApply := make([]DomainRelabelChange, 0)
	coldMap := make(map[string]DomainRelabelChange)
	for _, ch := range mapping.Changes {
		if e := st.S.Entries[ch.ID]; e != nil {
			if e.Domain != ch.NewDomain || e.Sensitive != ch.NewSensitive ||
				!slices.Equal(e.Categories, ch.NewCategories) || !slices.Equal(e.CatsRemoved, ch.NewCatsRemoved) {
				hotToApply = append(hotToApply, ch)
			}
			continue
		}
		coldMap[ch.ID] = ch
	}

	var coldChangedCount int
	if dryRun {
		rep.HotChanges = len(hotToApply)
		for _, ch := range hotToApply {
			countDir(ch)
		}
		if len(coldMap) > 0 {
			if err := st.S.StreamColdEntries(false, func(e *entry.Entry) error {
				ch, ok := coldMap[e.ID]
				if !ok {
					return nil
				}
				if e.Domain != ch.NewDomain || e.Sensitive != ch.NewSensitive ||
					!slices.Equal(e.Categories, ch.NewCategories) || !slices.Equal(e.CatsRemoved, ch.NewCatsRemoved) {
					coldChangedCount++
					countDir(ch)
				}
				return nil
			}); err != nil {
				return rep, fmt.Errorf("dry-run scan cold entries: %w", err)
			}
		}
		rep.ColdChanges = coldChangedCount
		rep.TotalChanges = rep.HotChanges + rep.ColdChanges
		rep.ElapsedMS = time.Since(t0).Milliseconds()
		return rep, nil
	}

	hotMutated := false
	for _, ch := range hotToApply {
		if e := st.S.Entries[ch.ID]; e != nil {
			if applyEntryLabels(e, ch.NewDomain, ch.NewSensitive, ch.NewCategories, ch.NewCatsRemoved) {
				rep.HotChanges++
				countDir(ch)
				hotMutated = true
			}
		}
	}
	if len(coldMap) > 0 {
		n, err := st.RewriteColdEntries(func(e *entry.Entry) bool {
			ch, ok := coldMap[e.ID]
			if !ok {
				return false
			}
			if applyEntryLabels(e, ch.NewDomain, ch.NewSensitive, ch.NewCategories, ch.NewCatsRemoved) {
				countDir(ch)
				return true
			}
			return false
		})
		if err != nil {
			return rep, fmt.Errorf("apply-mapping rewrite cold entries: %w", err)
		}
		rep.ColdChanges = n
	}
	if st.S.DomainRelabelVersion != rep.NewRelabelVersion {
		st.S.DomainRelabelVersion = rep.NewRelabelVersion
		hotMutated = true
	}
	if hotMutated {
		if _, err := st.SaveHotStateOnly(); err != nil {
			return rep, fmt.Errorf("apply-mapping save hot state: %w", err)
		}
	}
	rep.TotalChanges = rep.HotChanges + rep.ColdChanges
	rep.Applied = hotMutated || rep.ColdChanges > 0
	rep.ElapsedMS = time.Since(t0).Milliseconds()
	return rep, nil
}

// RollbackStoreDomainRelabel restores exact hot+cold labels and DomainRelabelVersion from a mapping file.
func RollbackStoreDomainRelabel(st *store.Store, mapping DomainRelabelMapping) (hotRestored, coldRestored int, changed bool, err error) {
	if st == nil || st.S == nil {
		return 0, 0, false, errors.New("nil store")
	}
	if mapping.Version != domainRelabelMappingVersion {
		return 0, 0, false, fmt.Errorf("unsupported relabel mapping version %d", mapping.Version)
	}
	coldMap := make(map[string]DomainRelabelChange)
	hotChanged := false
	for _, ch := range mapping.Changes {
		if e := st.S.Entries[ch.ID]; e != nil {
			if applyEntryLabels(e, ch.PrevDomain, ch.PrevSensitive, ch.PrevCategories, ch.PrevCatsRemoved) {
				hotRestored++
				hotChanged = true
			}
			continue
		}
		coldMap[ch.ID] = ch
	}
	if st.S.DomainRelabelVersion != mapping.PrevRelabelVersion {
		st.S.DomainRelabelVersion = mapping.PrevRelabelVersion
		hotChanged = true
	}
	if hotChanged {
		if _, err := st.SaveHotStateOnly(); err != nil {
			return hotRestored, 0, false, fmt.Errorf("rollback save hot state: %w", err)
		}
	}
	if len(coldMap) > 0 {
		n, rerr := st.RewriteColdEntries(func(e *entry.Entry) bool {
			ch, ok := coldMap[e.ID]
			if !ok {
				return false
			}
			return applyEntryLabels(e, ch.PrevDomain, ch.PrevSensitive, ch.PrevCategories, ch.PrevCatsRemoved)
		})
		if rerr != nil {
			return hotRestored, 0, hotChanged, fmt.Errorf("rollback rewrite cold entries: %w", rerr)
		}
		coldRestored = n
	}
	return hotRestored, coldRestored, hotChanged || coldRestored > 0, nil
}

func applyEntryLabels(e *entry.Entry, dom, sens string, cats []entry.Category, removed []string) bool {
	if e.Domain == dom && e.Sensitive == sens && slices.Equal(e.Categories, cats) && slices.Equal(e.CatsRemoved, removed) {
		return false
	}
	e.Domain = dom
	e.Sensitive = sens
	e.Categories = slices.Clone(cats)
	e.CatsRemoved = slices.Clone(removed)
	return true
}

func facetSetOf(facets, fallback []entry.Facet) map[entry.Facet]bool {
	src := facets
	if len(src) == 0 {
		src = fallback
	}
	out := make(map[entry.Facet]bool, len(src))
	for _, f := range src {
		if f.Valid() {
			out[f] = true
		}
	}
	return out
}

// collectDirtySourceIDs finds all hot+cold root non-work source entries that either carry dirty privacy labels
// on a work/empty domain, carry any health tier/label, or taint work entries / derived objects (rules, patterns,
// portrait claims, person facts) via members/merged_into/backing references.
func collectDirtySourceIDs(st *store.State, explicit map[string]string, derivedBacking map[string]bool) (map[string]bool, error) {
	_, audit, err := store.BuildPrivacyIndexWithAudit(st, explicit, true)
	if err != nil {
		return nil, err
	}
	type graphNode struct {
		mergedInto string
		members    []string
	}
	graph := make(map[string]graphNode)
	seeds := make(map[string]bool)
	sources := make(map[string]bool)

	scan := func(e *entry.Entry) error {
		if entry.IsUnknownBackingEntry(e) || e.ID == "" {
			return nil
		}
		info, ok := audit[e.ID]
		if !ok || info.Tier == entry.PrivacyWorkOrGeneral {
			return nil
		}
		mi := entry.BaseEntryID(e.MergedInto)
		if mi == e.ID {
			mi = ""
		}
		var mems []string
		for _, raw := range e.Members {
			if m := entry.BaseEntryID(raw); m != "" && m != e.ID {
				mems = append(mems, m)
			}
		}
		if mi != "" || len(mems) > 0 {
			graph[e.ID] = graphNode{mergedInto: mi, members: mems}
		}
		// (1) Work/empty domain currently blocked by privacy tags, legacy health text, or members/merged_into;
		// (2) Any owner_health entry (strictest contagion across all types);
		// (3) People fact/commitment entry currently non-work (drops person_fact cards);
		// (4) Any non-work entry referenced by active derived rules/patterns/portraits.
		if entry.IsKnownPublicDomain(e.Domain) ||
			info.Tier == entry.PrivacyOwnerHealth ||
			(e.Facet == entry.People && e.Status != entry.Retired && (e.Part == entry.PartFact || e.Part == entry.PartCommitment)) ||
			derivedBacking[e.ID] {
			seeds[e.ID] = true
		}
		return nil
	}
	for _, e := range st.Entries {
		_ = scan(e)
	}
	if err := st.StreamColdEntries(false, scan); err != nil {
		return nil, err
	}

	// Trace every seed down through member/merged_into chains to ALL non-work source entries,
	// including nested non-work members masked beneath a parent's own higher-tier label (e.g. cat:health or legacy_health_text).
	visited := make(map[string]bool, len(seeds))
	var walk func(id string)
	walk = func(id string) {
		id = entry.BaseEntryID(id)
		if id == "" || visited[id] {
			return
		}
		visited[id] = true
		info, ok := audit[id]
		if !ok || info.Tier == entry.PrivacyWorkOrGeneral {
			return
		}
		r := info.Reason
		isPropagated := strings.HasPrefix(r, "member:") || strings.HasPrefix(r, "merged_into:") || strings.HasPrefix(r, "dangling_")
		if !isPropagated {
			sources[id] = true
		}
		if gn, hasGraph := graph[id]; hasGraph {
			if gn.mergedInto != "" {
				walk(gn.mergedInto)
			}
			for _, m := range gn.members {
				walk(m)
			}
		}
	}
	for id := range seeds {
		walk(id)
	}
	return sources, nil
}

func planBidirectionalRelabel(e *entry.Entry, loc, candDir string, dec relabelDecision) (DomainRelabelChange, bool) {
	v := strings.ToLower(strings.TrimSpace(dec.Verdict))
	if v != entry.Work && v != entry.Life && v != entry.Health {
		return DomainRelabelChange{}, false
	}

	// Preserve any user-authored categories untouched.
	var newCats []entry.Category
	hasCat := func(name string) bool {
		for _, c := range newCats {
			if entry.CategoryOf(c.Name) == name {
				return true
			}
		}
		return false
	}
	for _, c := range e.Categories {
		if c.By == entry.ByUser {
			newCats = append(newCats, c)
		}
	}

	newRemoved := slices.Clone(e.CatsRemoved)
	newSens := ""
	newDom := e.Domain

	switch v {
	case entry.Work:
		if !entry.IsKnownPublicDomain(e.Domain) {
			newDom = entry.Work
		}
		// Keep empty domain as empty when already public and no other field changed.
	case entry.Life:
		newDom = entry.Life
		for _, raw := range dec.Categories {
			c := entry.CategoryOf(raw)
			if c != "" && c != entry.CatHealth && !hasCat(c) && !slices.Contains(newRemoved, c) {
				newCats = append(newCats, entry.Category{Name: c, By: entry.ByModel})
			}
		}
	case entry.Health:
		newDom = entry.Health
		if !hasCat(entry.CatHealth) && !slices.Contains(newRemoved, entry.CatHealth) {
			newCats = append(newCats, entry.Category{Name: entry.CatHealth, By: entry.ByModel})
		}
		for _, raw := range dec.Categories {
			c := entry.CategoryOf(raw)
			if c != "" && !hasCat(c) && !slices.Contains(newRemoved, c) {
				newCats = append(newCats, entry.Category{Name: c, By: entry.ByModel})
			}
		}
	}

	// Normalize category order for deterministic idempotency.
	sort.Slice(newCats, func(i, j int) bool {
		if newCats[i].Name != newCats[j].Name {
			return newCats[i].Name < newCats[j].Name
		}
		return newCats[i].By < newCats[j].By
	})
	if len(newCats) == 0 {
		newCats = nil
	}

	if newDom == e.Domain && newSens == e.Sensitive && slices.Equal(newCats, e.Categories) && slices.Equal(newRemoved, e.CatsRemoved) {
		return DomainRelabelChange{}, false
	}

	dir := candDir
	if candDir == "dirty_to_work" && v != entry.Work {
		dir = "reclassify"
	}
	reason := strings.TrimSpace(dec.Reason)
	if reason == "" {
		reason = "model_review"
	}
	return DomainRelabelChange{
		ID: e.ID, Location: loc, Direction: dir, Stage: "model", Reason: reason,
		PrevDomain: e.Domain, NewDomain: newDom,
		PrevSensitive: e.Sensitive, NewSensitive: newSens,
		PrevCategories: slices.Clone(e.Categories), NewCategories: newCats,
		PrevCatsRemoved: slices.Clone(e.CatsRemoved), NewCatsRemoved: newRemoved,
	}, true
}

func buildRelabelPayload(st *store.State, e *entry.Entry) relabelItemPayload {
	var parts []string
	addText := func(label, s string) {
		s = strings.TrimSpace(s)
		if s == "" {
			return
		}
		if label == "" {
			parts = append(parts, s)
		} else {
			parts = append(parts, label+": "+s)
		}
	}
	addText("", e.Text)
	addText("situation", e.Situation)
	addText("choice", e.Choice)
	addText("why", e.Why)
	addText("object", e.Object)
	addText("pitfall", e.Pitfall)
	addText("fix", e.Fix)
	body := strings.Join(parts, " | ")
	if runes := []rune(body); len(runes) > 700 {
		body = string(runes[:700]) + "…"
	}

	var scopes []string
	for _, sc := range e.Scopes {
		tok := strings.TrimSpace(sc.Kind)
		if sc.Name != "" {
			tok += ":" + strings.TrimSpace(sc.Name)
		}
		if tok != "" && !slices.Contains(scopes, tok) {
			scopes = append(scopes, tok)
			if len(scopes) >= 6 {
				break
			}
		}
	}
	var refs []string
	for _, ev := range st.EntryEvidence(e) {
		tok := ev.Source + ":" + ev.Space + ":" + ev.Ref
		if !slices.Contains(refs, tok) {
			refs = append(refs, tok)
			if len(refs) >= 4 {
				break
			}
		}
	}
	return relabelItemPayload{
		ID: e.ID, Facet: string(e.Facet), Type: e.Type, Part: e.Part,
		Subject: e.Subject, Person: e.Person, OriginSpace: e.OriginSpace,
		Scopes: scopes, SourceRefs: refs, Text: body,
	}
}

func relabelPayloadHash(promptHash string, p relabelItemPayload) string {
	b, _ := json.Marshal(p)
	h := sha256.New()
	h.Write([]byte(promptHash))
	h.Write([]byte{0})
	h.Write(b)
	return hex.EncodeToString(h.Sum(nil)[:12])
}

type relabelCacheRecord struct {
	Key      string          `json:"key"`
	ID       string          `json:"id"`
	Decision relabelDecision `json:"decision"`
}

func loadRelabelCache(path string) map[string]relabelDecision {
	out := map[string]relabelDecision{}
	if path == "" {
		return out
	}
	f, err := os.Open(path)
	if err != nil {
		return out
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var rec relabelCacheRecord
		if json.Unmarshal([]byte(line), &rec) == nil && rec.Key != "" && rec.Decision.Verdict != "" {
			out[rec.Key] = rec.Decision
		}
	}
	return out
}

func appendRelabelCache0600(path string, recs []relabelCacheRecord, mu *sync.Mutex) error {
	if path == "" || len(recs) == 0 {
		return nil
	}
	mu.Lock()
	defer mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	for _, r := range recs {
		b, err := json.Marshal(r)
		if err != nil {
			return err
		}
		if _, err := f.Write(append(b, '\n')); err != nil {
			return err
		}
	}
	_ = os.Chmod(path, 0o600)
	return f.Sync()
}

type slidingRPMGate struct {
	mu     sync.Mutex
	max    int
	window time.Duration
	times  []time.Time
}

func (g *slidingRPMGate) Wait(ctx context.Context) error {
	for {
		g.mu.Lock()
		now := time.Now()
		cut := now.Add(-g.window)
		keep := g.times[:0]
		for _, t := range g.times {
			if t.After(cut) {
				keep = append(keep, t)
			}
		}
		g.times = keep
		if len(g.times) < g.max {
			g.times = append(g.times, now)
			g.mu.Unlock()
			return nil
		}
		wait := g.times[0].Add(g.window).Sub(now) + 100*time.Millisecond
		g.mu.Unlock()
		if wait < 50*time.Millisecond {
			wait = 50 * time.Millisecond
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
}

func executeRelabelModel(ctx context.Context, candidates []*relabelCandidate, caller model.Model, sysPrompt, effort, cachePath string, batchSize, conc, rpm int) (map[string]relabelDecision, int, int, error) {
	cache := loadRelabelCache(cachePath)
	out := make(map[string]relabelDecision, len(candidates))
	var pending []*relabelCandidate
	cacheHits := 0
	for _, c := range candidates {
		if dec, ok := cache[c.hash]; ok {
			out[c.entry.ID] = dec
			cacheHits++
		} else {
			pending = append(pending, c)
		}
	}
	if len(pending) == 0 {
		return out, cacheHits, 0, nil
	}

	var batches [][]*relabelCandidate
	for i := 0; i < len(pending); i += batchSize {
		batches = append(batches, pending[i:min(i+batchSize, len(pending))])
	}

	gate := &slidingRPMGate{max: rpm, window: relabelRateWindow}
	var outMu, cacheMu sync.Mutex
	var firstErr error
	var errOnce sync.Once
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	ch := make(chan []*relabelCandidate, len(batches))
	for _, b := range batches {
		ch <- b
	}
	close(ch)

	totalCalls := 0
	var wg sync.WaitGroup
	for w := 0; w < conc; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for batch := range ch {
				if ctx.Err() != nil {
					return
				}
				decs, calls, err := callRelabelBatchWithRetry(ctx, caller, gate, sysPrompt, effort, batch)
				if err != nil {
					errOnce.Do(func() { firstErr = err; cancel() })
					return
				}
				var toCache []relabelCacheRecord
				outMu.Lock()
				totalCalls += calls
				for _, c := range batch {
					dec, ok := decs[c.entry.ID]
					if !ok {
						dec = relabelDecision{Verdict: "uncertain", Reason: "omitted_by_model"}
					}
					out[c.entry.ID] = dec
					toCache = append(toCache, relabelCacheRecord{Key: c.hash, ID: c.entry.ID, Decision: dec})
				}
				outMu.Unlock()
				if err := appendRelabelCache0600(cachePath, toCache, &cacheMu); err != nil {
					errOnce.Do(func() { firstErr = err; cancel() })
					return
				}
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return nil, cacheHits, totalCalls, firstErr
	}
	return out, cacheHits, totalCalls, nil
}

func callRelabelBatchWithRetry(ctx context.Context, caller model.Model, gate *slidingRPMGate, sysPrompt, effort string, batch []*relabelCandidate) (map[string]relabelDecision, int, error) {
	decs, err := callDomainRelabelBatch(ctx, caller, gate, sysPrompt, effort, batch)
	if err != nil {
		return nil, 1, err
	}
	calls := 1
	var missing []*relabelCandidate
	for _, c := range batch {
		if _, ok := decs[c.entry.ID]; !ok {
			missing = append(missing, c)
		}
	}
	if len(missing) > 0 {
		decs2, err := callDomainRelabelBatch(ctx, caller, gate, sysPrompt, effort, missing)
		calls++
		if err != nil {
			return nil, calls, err
		}
		for k, v := range decs2 {
			decs[k] = v
		}
	}
	return decs, calls, nil
}

func callDomainRelabelBatch(ctx context.Context, caller model.Model, gate *slidingRPMGate, sysPrompt, effort string, batch []*relabelCandidate) (map[string]relabelDecision, error) {
	items := make([]relabelItemPayload, 0, len(batch))
	validIDs := make(map[string]bool, len(batch))
	for _, c := range batch {
		validIDs[c.entry.ID] = true
		items = append(items, c.payload)
	}
	payload, err := json.Marshal(struct {
		Items []relabelItemPayload `json:"items"`
	}{Items: items})
	if err != nil {
		return nil, err
	}
	if gate != nil {
		if err := gate.Wait(ctx); err != nil {
			return nil, err
		}
	}
	ans, err := caller.Complete(ctx, model.Request{
		Step: "triage", Tier: model.Small, System: sysPrompt,
		User: string(payload), MaxTokens: 8192, Schema: domainRelabelSchema, Effort: strings.TrimSpace(effort),
	})
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Results []struct {
			ID         string   `json:"id"`
			V          string   `json:"v"`
			Verdict    string   `json:"verdict"`
			C          []string `json:"c"`
			Categories []string `json:"categories"`
			R          string   `json:"r"`
			Reason     string   `json:"reason"`
		} `json:"results"`
	}
	rawJSON := extractJSONObject(ans.Text)
	if err := json.Unmarshal([]byte(rawJSON), &parsed); err != nil {
		return nil, fmt.Errorf("parse domain relabel model response: %w", err)
	}
	out := make(map[string]relabelDecision, len(parsed.Results))
	for _, item := range parsed.Results {
		rawV := strings.ToLower(strings.TrimSpace(item.V))
		if rawV == "" {
			rawV = strings.ToLower(strings.TrimSpace(item.Verdict))
		}
		var v string
		switch rawV {
		case "w", entry.Work:
			v = entry.Work
		case "l", entry.Life:
			v = entry.Life
		case "h", entry.Health:
			v = entry.Health
		case "u", "uncertain":
			v = "uncertain"
		}
		if validIDs[item.ID] && v != "" {
			rawCats := item.C
			if len(rawCats) == 0 {
				rawCats = item.Categories
			}
			var cats []string
			for _, raw := range rawCats {
				if c := entry.CategoryOf(raw); c != "" && !slices.Contains(cats, c) {
					cats = append(cats, c)
				}
			}
			reason := strings.TrimSpace(item.R)
			if reason == "" {
				reason = strings.TrimSpace(item.Reason)
			}
			out[item.ID] = relabelDecision{Verdict: v, Categories: cats, Reason: reason}
		}
	}
	return out, nil
}

func extractJSONObject(s string) string {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "```") {
		if nl := strings.IndexByte(s, '\n'); nl >= 0 {
			s = s[nl+1:]
		}
		if end := strings.LastIndex(s, "```"); end >= 0 {
			s = s[:end]
		}
		s = strings.TrimSpace(s)
	}
	if i := strings.IndexByte(s, '{'); i >= 0 {
		if j := strings.LastIndexByte(s, '}'); j > i {
			return s[i : j+1]
		}
	}
	return s
}

func writeJSONAtomic0600(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.tmp.%d", path, time.Now().UnixNano())
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

// ReadDomainRelabelMapping loads a saved mapping file for rollback.
func ReadDomainRelabelMapping(path string) (DomainRelabelMapping, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return DomainRelabelMapping{}, err
	}
	var m DomainRelabelMapping
	if err := json.Unmarshal(raw, &m); err != nil {
		return DomainRelabelMapping{}, err
	}
	sort.Slice(m.Changes, func(i, j int) bool { return m.Changes[i].ID < m.Changes[j].ID })
	return m, nil
}
