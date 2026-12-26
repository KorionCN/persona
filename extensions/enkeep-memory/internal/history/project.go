package history

import (
	"sort"
	"strings"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/settle"
)

// Slot settlement types and helpers shared by the history executor and zero-model
// archive replay. Raw model answer parsing, citation verification, speaker
// attribution, and entry projection live exclusively in internal/curate
// (history_bridge.go) so the history lane reuses the daily extraction pipeline
// with no duplicate projection code.

// SlotSettlement is one slot's pure settlement result for a unit/population.
type SlotSettlement struct {
	Slot     string          `json:"slot"`
	Core     bool            `json:"core"`
	Spec     settle.SlotSpec `json:"spec"`
	Records  []settle.Record `json:"records"`
	Decision settle.Decision `json:"decision"`
}

// UnitProjection is the deterministic result of projecting one archived or
// fresh contract answer (single-day or multi-day batch).
type UnitProjection struct {
	Item            QueueItem        `json:"item"`
	BatchDays       []string         `json:"batch_days,omitempty"`
	AsOf            string           `json:"as_of"`
	RawAnswer       string           `json:"-"`
	AnswerBytes     int              `json:"answer_bytes"`
	Observations    int              `json:"observations"`
	Facts           int              `json:"facts,omitempty"`
	NonRealFiltered int              `json:"non_real_filtered"`
	Entries         []*entry.Entry   `json:"entries"`
	SlotResults     []SlotSettlement `json:"slot_results,omitempty"`
}

// resolveHistorySlot delegates deterministic slot inference to the shared
// settle.ResolveEntrySlot resolver so history-lane settlement uses the exact
// same explicit slot: flag, Subject+Predicate, weak-alias narrowing, and
// Subject/Person ownership guards as curate.ResolveEntrySlot.
func resolveHistorySlot(e *entry.Entry) (string, settle.SlotSpec, bool) {
	res, ok := settle.ResolveEntrySlot(e)
	if !ok {
		return "", settle.SlotSpec{}, false
	}
	return res.Slot, res.Spec, true
}

// asOfDay extracts the YYYY-MM-DD settlement day from an RFC3339 timestamp or
// accepts a bare YYYY-MM-DD string.
func asOfDay(nowRFC string) string {
	s := strings.TrimSpace(nowRFC)
	if len(s) >= 10 && s[4] == '-' && s[7] == '-' {
		return s[:10]
	}
	return s
}

// HistoryEntryToRecord projects one persisted/produced entry into a settle
// Record, copying the evidence and valid-time block so settlement never aliases
// the entry. It is the history-package counterpart of curate.EntryToSettleRecord.
//
// Intentional legacy valid-time reading: history-lane entries carry no
// post-hoc applicability corrections; claims wiring for history projection is
// tracked separately (listed in exit-audit not_seen).
func HistoryEntryToRecord(e *entry.Entry, slot string, spec settle.SlotSpec) settle.Record {
	val := settle.NormalizeValue(e.Target, nil)
	if strings.TrimSpace(val) == "" {
		val = settle.NormalizeValue(e.Text, nil)
	}
	return historyEntryToRecordWithValue(e, slot, val)
}

func historyEntryToRecord(e *entry.Entry, res settle.SlotResolution) settle.Record {
	val := strings.TrimSpace(res.Value)
	if val == "" {
		val = settle.NormalizeValue(e.Target, nil)
	}
	if strings.TrimSpace(val) == "" {
		val = settle.NormalizeValue(e.Text, nil)
	}
	return historyEntryToRecordWithValue(e, res.Slot, val)
}

func historyEntryToRecordWithValue(e *entry.Entry, slot, value string) settle.Record {
	rec := settle.Record{
		ID:    e.ID,
		Slot:  slot,
		Value: value,
		Kind:  e.Kind,
		Qual:  e.Qual,
		Evs:   append([]entry.Evidence(nil), e.Evidence...),
	}
	if e.Vt != nil {
		vt := *e.Vt
		rec.Vt = &vt
	}
	return rec
}

// populationSlotIndex caches resolved settle records per slot for a fixed
// existing population so multi-unit replays do not re-scan the entire store
// per unit.
type populationSlotIndex struct {
	bySlot map[string][]settle.Record
}

func indexPopulationBySlot(population []*entry.Entry) *populationSlotIndex {
	idx := &populationSlotIndex{bySlot: make(map[string][]settle.Record)}
	idx.appendEntries(population)
	return idx
}

func (idx *populationSlotIndex) appendEntries(entries []*entry.Entry) {
	if idx == nil || len(entries) == 0 {
		return
	}
	if idx.bySlot == nil {
		idx.bySlot = make(map[string][]settle.Record)
	}
	for _, e := range entries {
		res, ok := settle.ResolveEntrySlot(e)
		if !ok {
			continue
		}
		idx.bySlot[res.Slot] = append(idx.bySlot[res.Slot], historyEntryToRecord(e, res))
	}
}

// SettleUnitProjection runs the shared pure settler strictly for the slots
// touched by p.Entries, combining each touched slot's new records with any
// matching incumbents from population. Slots not referenced by p.Entries are
// skipped so per-unit settlement stays bounded regardless of population size.
// corrections is the shared corrections.jsonl log scoped by the settler itself.
// asOf is the deterministic settlement day (YYYY-MM-DD).
func SettleUnitProjection(p *UnitProjection, population []*entry.Entry, corrections []settle.CorrectionEvent, asOf string, aliases map[string]string) {
	if p == nil {
		return
	}
	type slotBucket struct {
		slot     string
		spec     settle.SlotSpec
		recs     []settle.Record
		unitRecs []settle.Record
	}
	buckets := map[string]*slotBucket{}
	var order []string
	for _, e := range p.Entries {
		res, ok := settle.ResolveEntrySlot(e)
		if !ok {
			continue
		}
		b, exists := buckets[res.Slot]
		if !exists {
			b = &slotBucket{slot: res.Slot, spec: res.Spec}
			buckets[res.Slot] = b
			order = append(order, res.Slot)
		}
		b.unitRecs = append(b.unitRecs, historyEntryToRecord(e, res))
	}
	if len(order) == 0 {
		p.SlotResults = []SlotSettlement{}
		return
	}
	for _, e := range population {
		res, ok := settle.ResolveEntrySlot(e)
		if !ok {
			continue
		}
		b, exists := buckets[res.Slot]
		if !exists {
			continue
		}
		b.recs = append(b.recs, historyEntryToRecord(e, res))
	}
	sort.Strings(order)
	p.SlotResults = make([]SlotSettlement, 0, len(order))
	for _, slot := range order {
		b := buckets[slot]
		recs := append(b.recs, b.unitRecs...)
		d := settle.Settle(settle.Input{
			Slot:          slot,
			Spec:          b.spec,
			Records:       recs,
			Corrections:   corrections,
			AsOf:          asOf,
			EntityAliases: aliases,
		})
		p.SlotResults = append(p.SlotResults, SlotSettlement{
			Slot:     slot,
			Core:     b.spec.IsCore(),
			Spec:     b.spec,
			Records:  recs,
			Decision: d,
		})
	}
}

func settleUnitProjectionWithIndex(p *UnitProjection, popIdx *populationSlotIndex, corrections []settle.CorrectionEvent, asOf string, aliases map[string]string) {
	if p == nil {
		return
	}
	type slotBucket struct {
		slot     string
		spec     settle.SlotSpec
		unitRecs []settle.Record
	}
	buckets := map[string]*slotBucket{}
	var order []string
	for _, e := range p.Entries {
		res, ok := settle.ResolveEntrySlot(e)
		if !ok {
			continue
		}
		b, exists := buckets[res.Slot]
		if !exists {
			b = &slotBucket{slot: res.Slot, spec: res.Spec}
			buckets[res.Slot] = b
			order = append(order, res.Slot)
		}
		b.unitRecs = append(b.unitRecs, historyEntryToRecord(e, res))
	}
	if len(order) == 0 {
		p.SlotResults = []SlotSettlement{}
		return
	}
	sort.Strings(order)
	p.SlotResults = make([]SlotSettlement, 0, len(order))
	for _, slot := range order {
		b := buckets[slot]
		var popRecs []settle.Record
		if popIdx != nil {
			popRecs = popIdx.bySlot[slot]
		}
		recs := make([]settle.Record, 0, len(popRecs)+len(b.unitRecs))
		recs = append(recs, popRecs...)
		recs = append(recs, b.unitRecs...)
		d := settle.Settle(settle.Input{
			Slot:          slot,
			Spec:          b.spec,
			Records:       recs,
			Corrections:   corrections,
			AsOf:          asOf,
			EntityAliases: aliases,
		})
		p.SlotResults = append(p.SlotResults, SlotSettlement{
			Slot:     slot,
			Core:     b.spec.IsCore(),
			Spec:     b.spec,
			Records:  recs,
			Decision: d,
		})
	}
}
