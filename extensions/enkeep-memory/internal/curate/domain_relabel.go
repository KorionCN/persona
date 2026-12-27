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

// DomainRelabelSystemPrompt defines the semantic classification rules without keyword lists or ID/name special cases.
const DomainRelabelSystemPrompt = `你负责对用户个人知识库里的记忆条目做严格的隐私域与敏感类目重标。
请只依据每条条目的正文内容与已有结构字段（facet、type、part、subject、person、origin_space、scopes、source_refs），判断这条记忆在“普通工作空间”能否出现，以及它的真实隐私域归属。绝不脑补正文未提及的私人用途。

核心判断原则：
A. 看“所服务的事物本质”，同时守住“通用基础设施”边界：
   - 凡是直接承载用户非工作私人领域业务内容的条目（传统文化/宗教科仪/经韵乐谱/术数命理/传统医药偏方、个人文创或副业商业筹备、个人小说/文学创作、个人签证/移民/律所事务、个人健康/家庭私事），即使包含工程或协作词汇（代码、开关、评测、F1、管线、归档、单测、部署、写作流程、邮件翻译），仍归属 "l"（涉健康则 "h"）。
   - 反之，纯基础设施与共享平台运维（服务器、VPS、网关、反向代理、端口、防火墙、DNS、Git 仓库权限/Deploy key、CI 门禁、构建机、开发环境与存储网络运维），无论上面部署、托管或接入了哪些服务或仓库，一律判 "w"。
B. 区分“混合夹带私事”与“纯通用原则带项目来源/示例”：
   - 若一条记忆的正文（或 subject/why/object）本身明确叙述或夹带了用户的私人生活、宗教修行边界、命理术数、个人副业、个人休假/签证安排或个人健康信息，即使表面写成工作流或交互习惯，仍从严判 "l"（涉健康则 "h"）。
   - 反之，若条目正文是纯通用软件工程、通用 UI 设计、通用模型核验或 Agent 协作原则（只因产生于某项目 scopes 或泛泛举例提及某页面/样例，本身不暴露用户私人兴趣或私事），一律判 "w"。
C. 内容优先于来源渠道：
   - 不因来自工作群或编程会话就把私人事务/业余业务判为 "w"；也不因来自个人空间或私人聊天工具就把纯通用工程方法或同行工作交流判成非工作。

分类定义（输出紧凑字段 v，仅非 w 时填 c 与 r）：
1. v="w"（工作或通用工程/协作）：
   - 本职软件/系统/硬件工程、公司业务与组织架构（子公司归属、工作履历、集团内调动等，只要正文未提个人签证/移民/休假即判 "w"）、数据分析、通用基础设施与共享平台运维。
   - 纯通用工程规范、UI/产品设计原则、模型核验与 Agent 协作原则、沟通与信息核实习惯。
   - 职场同事或行业同行（即使在私人聊天中讨论）的公司业务、系统建设、技术观点与同事的休假/出差安排。
   - 健康/医疗相关的纯工程研发（数据同步脚本、SDK/API/权限排查、医疗或健康产品技术开发），以及仅把生活词用作技术术语或测试样例的内容。
   - v="w" 时省略 c 和 r（或 c=[], r=""）；工程预算/API费用、同事工作关系、工作抱怨绝不贴隐私类目。

2. v="l"（用户本人的非工作私人生活）：
   - 用户本人或亲友的签证/移民/护照/律所/个人身份事务，以及用户本人的跨国远程办公身份限制、休假/假期行程计划、个人与律师的邮件/材料沟通规范。
   - 家庭、伴侣、婚恋、亲子、私人生活日常、宠物、个人租房买房、搬家、对亲友的私人社交评价，以及与熟人/朋友的非工作私人日常闲聊（如私家车、买房、个人消费感受等与工作业务无关的话题）。
   - 用户个人薪资资产、房贷车贷、个人投资理财、税务账单、私家车、日常私人消费。
   - 用户个人的非工作业余兴趣、私人创作与非本职副业/商业筹备（含小说/文学创作、传统文化/宗教/科仪/乐谱/术数命理研习及其专用业务内容/数据管线/评测、个人文创/电商副业、旅游摄影爱好等）。
   - v="l" 时，c 仅从 ["finance","relationships","emotion","legal_id"] 中按实际暴露的隐私维度选填（不得填 "health"）；普通个人兴趣或创作可留空。r 填 ≤12 字简短分类，严禁复述正文。

3. v="h"（用户本人的身体健康与医疗隐私）：
   - 用户本人的体检、看病就诊、疾病诊断、身体症状、服药用药、手术康复、心理或情绪健康问题。
   - 用户本人的真实体征与睡眠作息（心率、HRV、血压、血氧、血糖、体重、睡眠质量/熬夜作息）及个人健康汇报/隐私边界偏好。
   - v="h" 时，c 必须包含 "health"，可按需附加其他真实涉及的类目；r 填 ≤12 字简短分类。

4. v="u"（拿不准）：
   - 正文过短或指代严重缺失（如只剩无法判断性质的孤立项目代号或碎片），无法判断属于工作还是用户私人生活/健康时选 "u"，绝不猜测。r 填 ≤12 字原因。

输出要求：只输出一个合法 JSON 对象，不要使用 Markdown 代码块，不要附加任何解释文字。输入中的每一个 id 必须恰好输出一条记录，严禁遗漏。格式示例：{"results":[{"id":"e1","v":"w"},{"id":"e2","v":"l","c":["legal_id"],"r":"个人签证事务"},{"id":"e3","v":"h","c":["health"],"r":"个人体征睡眠"},{"id":"e4","v":"u","r":"归属不明"}]}`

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
		if entry.IsGuardrailExempt(e) && entry.CanExemptGuardrail(e) {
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
		if ch.Location == "cold" {
			coldMap[ch.ID] = ch
			continue
		}
		if e := st.S.Entries[ch.ID]; e != nil {
			if applyEntryLabels(e, ch.PrevDomain, ch.PrevSensitive, ch.PrevCategories, ch.PrevCatsRemoved) {
				hotRestored++
				hotChanged = true
			}
		}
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
