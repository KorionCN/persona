package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/ledger"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/overview"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/portrait"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/store"
)

type privacyStatsRow struct {
	ID                 string            `json:"id"`
	Kind               string            `json:"kind"`
	Facet              string            `json:"facet,omitempty"`
	Status             string            `json:"status,omitempty"`
	Location           string            `json:"location,omitempty"`
	OriginSpace        string            `json:"origin_space,omitempty"`
	CurrentWorkAllowed bool              `json:"current_work_allowed"`
	NewWorkAllowed     bool              `json:"new_work_allowed"`
	NewOwnSpaceAllowed bool              `json:"new_own_space_allowed,omitempty"`
	Tier               entry.PrivacyTier `json:"tier"`
	Reason             string            `json:"reason"`
	InFrozen140        bool              `json:"in_frozen_140,omitempty"`
	InQuarantine13     bool              `json:"in_quarantine_13,omitempty"`
	MixedWorkLifeKept  bool              `json:"mixed_work_life_kept,omitempty"`
}

type privacyGroupStats struct {
	Total              int            `json:"total"`
	CurrentWorkAllowed int            `json:"current_work_allowed"`
	NewWorkAllowed     int            `json:"new_work_allowed"`
	NewOwnSpaceAllowed int            `json:"new_own_space_allowed,omitempty"`
	DroppedFromWork    int            `json:"dropped_from_work,omitempty"`
	AddedToWork        int            `json:"added_to_work,omitempty"`
	MixedWorkLifeKept  int            `json:"mixed_work_life_kept,omitempty"`
	ByTier             map[string]int `json:"by_tier"`
	ByReason           map[string]int `json:"by_reason,omitempty"`
}

type privacyStatsSummary struct {
	BuildMS        int64                         `json:"build_ms"`
	HeapDeltaBytes int64                         `json:"heap_delta_bytes"`
	KnownEntries   int                           `json:"known_entries"`
	NonWorkEntries int                           `json:"non_work_entries"`
	ByKind         map[string]*privacyGroupStats `json:"by_kind"`
	WatchGroups    map[string]*privacyGroupStats `json:"watch_groups,omitempty"`
	ByOriginSpace  map[string]*privacyGroupStats `json:"by_origin_space,omitempty"`
	MixedKeptIDs   []string                      `json:"mixed_work_life_kept_ids,omitempty"`
	EngRules       []privacyStatsRow             `json:"eng_rules,omitempty"`
}

func privacyStatsCmd(args []string) error {
	fs := flag.NewFlagSet("privacy-stats", flag.ContinueOnError)
	stateDir := fs.String("state", "", "read-only state directory")
	outPath := fs.String("out", "", "optional JSONL output file for content-free per-item rows")
	spaceDomRaw := fs.String("space-domains", "", "comma-separated explicit space=domain pairs")
	frozenPath := fs.String("frozen", "", "optional JSON file with frozen 140 ids")
	quarPath := fs.String("quarantine", "", "optional JSON file with temp-blocked 13 ids")
	engRulesRaw := fs.String("eng-rules", "", "optional comma-separated engineering rule ids")
	if err := fs.Parse(args); err != nil || strings.TrimSpace(*stateDir) == "" {
		if err != nil {
			return err
		}
		return errors.New("-state is required")
	}
	explicit, engSet := map[string]string{}, map[string]bool{}
	for _, tok := range strings.Split(*spaceDomRaw, ",") {
		if k, v, ok := strings.Cut(strings.TrimSpace(tok), "="); ok && strings.TrimSpace(k) != "" && strings.TrimSpace(v) != "" {
			explicit[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
		}
	}
	for _, id := range strings.Split(*engRulesRaw, ",") {
		if id = strings.TrimSpace(id); id != "" {
			engSet[id] = true
		}
	}
	loadQ := func(p string) *entry.ExitQuarantine {
		if raw, err := os.ReadFile(strings.TrimSpace(p)); err == nil {
			q, _, _ := entry.ParseExitQuarantine(raw)
			return q
		}
		return nil
	}
	return runPrivacyStats(*stateDir, *outPath, explicit, loadQ(*frozenPath), loadQ(*quarPath), engSet, os.Stdout)
}

func runPrivacyStats(dir, outPath string, explicit map[string]string, frozen, quar *entry.ExitQuarantine, engSet map[string]bool, w io.Writer) error {
	opened, err := store.OpenWithOptions(dir, store.OpenOptions{LazyEvidence: true, LazyLedgers: true})
	if err != nil {
		return err
	}
	st := opened.S
	runtime.GC()
	var m0, m1 runtime.MemStats
	runtime.ReadMemStats(&m0)
	t0 := time.Now()
	idx, audit, err := store.BuildPrivacyIndexWithAudit(st, explicit, true)
	if err != nil {
		return err
	}
	buildMS := time.Since(t0).Milliseconds()
	runtime.GC()
	runtime.ReadMemStats(&m1)
	var outW *bufio.Writer
	if outPath != "" {
		f, err := os.Create(outPath)
		if err != nil {
			return err
		}
		defer f.Close()
		outW = bufio.NewWriterSize(f, 64<<10)
		defer outW.Flush()
	}
	sum := privacyStatsSummary{
		BuildMS: buildMS, HeapDeltaBytes: int64(m1.HeapAlloc) - int64(m0.HeapAlloc),
		KnownEntries: idx.KnownCount(), NonWorkEntries: len(idx.NonWork),
		ByKind: map[string]*privacyGroupStats{}, WatchGroups: map[string]*privacyGroupStats{}, ByOriginSpace: map[string]*privacyGroupStats{},
	}
	bump := func(m map[string]*privacyGroupStats, key string, r privacyStatsRow, allReasons bool) {
		g := m[key]
		if g == nil {
			g = &privacyGroupStats{ByTier: map[string]int{}, ByReason: map[string]int{}}
			m[key] = g
		}
		g.Total++
		g.ByTier[string(r.Tier)]++
		if r.CurrentWorkAllowed {
			g.CurrentWorkAllowed++
		}
		if r.NewWorkAllowed {
			g.NewWorkAllowed++
		}
		if r.NewOwnSpaceAllowed {
			g.NewOwnSpaceAllowed++
		}
		if r.CurrentWorkAllowed && !r.NewWorkAllowed {
			g.DroppedFromWork++
			g.ByReason[r.Reason]++
		} else if allReasons {
			g.ByReason[r.Reason]++
		}
		if !r.CurrentWorkAllowed && r.NewWorkAllowed {
			g.AddedToWork++
		}
		if r.MixedWorkLifeKept {
			g.MixedWorkLifeKept++
		}
	}
	record := func(r privacyStatsRow) {
		r.InFrozen140, r.InQuarantine13 = frozen.Has(r.ID), quar.Has(r.ID)
		isLive := true
		switch r.Kind {
		case "rule":
			isLive = r.Status == string(ledger.StatusActive) || r.Status == string(ledger.StatusHard)
		case "pattern":
			isLive = r.Status == overview.Core || r.Status == overview.Scoped
		case "portrait_claim":
			isLive = r.Status == entry.PortraitStatusConfirmed
		}
		r.NewWorkAllowed = isLive && entry.AllowInScene(r.Tier, r.OriginSpace, entry.SceneRequest{CallerScene: entry.SceneWorkSpace, Mode: entry.InjectOnDemand})
		if r.OriginSpace != "" {
			r.NewOwnSpaceAllowed = entry.AllowInScene(r.Tier, r.OriginSpace, entry.SceneRequest{CallerScene: entry.SceneWorkSpace, Space: r.OriginSpace, Mode: entry.InjectOnDemand})
		}
		bump(sum.ByKind, r.Kind, r, false)
		if r.Kind == "entry" && r.Location == "hot" && r.Status != string(entry.Retired) && r.Status != string(entry.Dormant) {
			bump(sum.ByKind, "entry_hot_live", r, false)
		}
		if r.Kind == "rule" && (r.Status == string(ledger.StatusActive) || r.Status == string(ledger.StatusHard)) {
			bump(sum.ByKind, "rule_active", r, false)
		}
		if r.Kind == "pattern" && (r.Status == overview.Core || r.Status == overview.Scoped) {
			bump(sum.ByKind, "pattern_live", r, false)
		}
		if r.Kind == "portrait_claim" && r.Status == entry.PortraitStatusConfirmed {
			bump(sum.ByKind, "portrait_confirmed", r, false)
		}
		if r.InFrozen140 {
			bump(sum.WatchGroups, "frozen_140", r, true)
		}
		if r.InQuarantine13 {
			bump(sum.WatchGroups, "temp_blocked_13", r, true)
		}
		if r.Kind == "entry" && r.OriginSpace != "" {
			bump(sum.ByOriginSpace, r.OriginSpace, r, true)
		}
		if r.MixedWorkLifeKept {
			sum.MixedKeptIDs = append(sum.MixedKeptIDs, r.ID)
		}
		if outW != nil {
			b, _ := json.Marshal(r)
			_, _ = outW.Write(append(b, '\n'))
		}
	}
	mainlineBlocked := func(dom, sp string, cats []string) bool {
		sp = strings.ToLower(strings.TrimSpace(sp))
		return !entry.IsKnownPublicDomain(dom) || sp == "health" || sp == "life" || sp == "life-space" || sp == "personal" || len(cats) > 0
	}
	personFact, personPriv := map[string][]string{}, map[string][]string{}
	emitEntry := func(e *entry.Entry, loc string) {
		if entry.IsUnknownBackingEntry(e) || e.ID == "" {
			return
		}
		info := audit[e.ID]
		record(privacyStatsRow{
			ID: e.ID, Kind: "entry", Facet: string(e.Facet), Status: string(e.Status), Location: loc, OriginSpace: e.OriginSpace,
			CurrentWorkAllowed: !mainlineBlocked(e.Domain, e.OriginSpace, nil), Tier: info.Tier, Reason: info.Reason, MixedWorkLifeKept: info.MixedWorkLifeKept,
		})
		if e.Facet == entry.People && e.Person != "" && e.Status != entry.Retired {
			if e.Part == entry.PartFact || e.Part == entry.PartCommitment {
				personFact[e.Person] = append(personFact[e.Person], e.ID)
			} else if e.Part == entry.PartUserEval || e.Part == entry.PartInferred {
				personPriv[e.Person] = append(personPriv[e.Person], e.ID)
			}
		}
	}
	for _, e := range st.Entries {
		emitEntry(e, "hot")
	}
	_ = st.StreamColdEntries(false, func(e *entry.Entry) error { emitEntry(e, "cold"); return nil })
	ruleTiers := map[string]entry.PrivacyTier{}
	if ls, err := ledger.LoadState(dir); err == nil && ls != nil {
		for _, r := range ls.Rules {
			if r == nil {
				continue
			}
			t, reason := ledger.ComputeRulePrivacyTier(r, idx.Lookup, st.DomainRelabelVersion, explicit)
			ruleTiers[r.ID] = t
			row := privacyStatsRow{
				ID: r.ID, Kind: "rule", Status: string(r.Status), Location: "derived", OriginSpace: r.OriginSpace,
				CurrentWorkAllowed: r.Active() && !mainlineBlocked("", r.OriginSpace, r.Categories), Tier: t, Reason: reason,
			}
			record(row)
			if engSet[r.ID] || (r.Active() && t != entry.PrivacyWorkOrGeneral) {
				row.NewWorkAllowed = entry.AllowInScene(t, r.OriginSpace, entry.SceneRequest{CallerScene: entry.SceneWorkSpace, Mode: entry.InjectOnDemand})
				sum.EngRules = append(sum.EngRules, row)
			}
		}
	}
	if raw, err := os.ReadFile(filepath.Join(dir, overview.File)); err == nil {
		var ov overview.State
		if json.Unmarshal(raw, &ov) == nil {
			for _, p := range ov.Patterns {
				if p == nil {
					continue
				}
				t, reason, mixed := overview.ComputePatternPrivacyTier(p, idx.Lookup, st.DomainRelabelVersion, explicit)
				live := p.Lifecycle == overview.Core || p.Lifecycle == overview.Scoped
				record(privacyStatsRow{
					ID: p.ID, Kind: "pattern", Facet: p.Facet, Status: p.Lifecycle, Location: "derived", OriginSpace: p.OriginSpace,
					CurrentWorkAllowed: live && !mainlineBlocked("", p.OriginSpace, p.Categories), Tier: t, Reason: reason, MixedWorkLifeKept: mixed,
				})
			}
		}
	}
	if p, err := portrait.LoadExisting(dir); err == nil && p != nil {
		ruleLookup := func(id string) (entry.PrivacyTier, bool) { t, ok := ruleTiers[id]; return t, ok }
		for _, cl := range p.AllClaims() {
			t, reason := portrait.ComputeClaimPrivacyTier(cl, idx.Lookup, ruleLookup, st.DomainRelabelVersion, explicit)
			cur := cl.Status == entry.PortraitStatusConfirmed && !entry.IsSensitivePortraitDim(cl.Dimension) && !mainlineBlocked("", cl.OriginSpace, cl.Categories)
			record(privacyStatsRow{
				ID: cl.ID, Kind: "portrait_claim", Facet: cl.Dimension, Status: cl.Status, Location: "derived",
				OriginSpace: cl.OriginSpace, CurrentWorkAllowed: cur, Tier: t, Reason: reason,
			})
		}
	}
	for pid, fids := range personFact {
		ft, pt := entry.ClassifyPersonExportTiers(fids, personPriv[pid], idx.Lookup)
		record(privacyStatsRow{ID: pid, Kind: "person_fact", Location: "derived", CurrentWorkAllowed: true, Tier: ft, Reason: string(ft)})
		if len(personPriv[pid]) > 0 {
			record(privacyStatsRow{ID: pid, Kind: "person_private", Location: "derived", CurrentWorkAllowed: false, Tier: pt, Reason: string(pt)})
		}
	}
	slices.Sort(sum.MixedKeptIDs)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(sum)
}
