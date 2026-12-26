package history

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/settle"
)

// Zero-model replay: because every raw contract answer is packed in the monthly
// archive and projection runs through the shared daily pipeline (BatchProcessor),
// recovering archived facts or changing a settlement rule costs ZERO model calls.
// ReplayArchiveMonth streams archived RawEntries (supporting both legacy single-day
// and multi-day/multi-part records), reconstructs KB days, re-projects via
// BatchProcessor.ReplayBatch, and re-runs internal/settle without calling any model
// or writing state.

// ErrStoreMissing is returned by replay/purge entry points without a Store.
var ErrStoreMissing = errors.New("history: store is required")

// ErrProcessorMissing is returned when RunExecute or ReplayArchiveMonth is invoked
// without an injected BatchProcessor.
var ErrProcessorMissing = errors.New("history: batch processor is required")

// ReplayOptions controls one month replay.
type ReplayOptions struct {
	// AsOf is the deterministic settlement day (YYYY-MM-DD or RFC3339).
	AsOf string
	// NowRFC stamps projected entries' Updated field; defaults to a fixed
	// deterministic value when empty so replay output is stable.
	NowRFC string
	// Language is the BCP-47 contract language passed to BatchProcessor.
	Language string
	// KB reads the source day lines needed for daily citation verification.
	KB KBReader
	// Processor runs the shared daily verification and projection core.
	Processor BatchProcessor
	// Privacy optionally filters KB messages during replay.
	Privacy InputPrivacy
	// Corrections is the correction/tombstone log for settlement.
	Corrections []settle.CorrectionEvent
	// Aliases is the deterministic value-normalization alias map.
	Aliases map[string]string
	// Population is the existing entry population (live + committed) settled
	// alongside each archived unit's records; nil settles each unit alone.
	Population SlotPopulationProvider
}

// ReplayMonthReport aggregates a month replay.
type ReplayMonthReport struct {
	Month          string            `json:"month"`
	RawEntries     int               `json:"raw_entries"`
	Projections    int               `json:"projections"`
	Entries        int               `json:"entries"`
	Facts          int               `json:"facts,omitempty"`
	Observations   int               `json:"observations,omitempty"`
	SlotResults    int               `json:"slot_results"`
	CurrentValues  int               `json:"current_values"`
	Historical     int               `json:"historical_values"`
	Dropped        int               `json:"dropped"`
	ModelCalls     int               `json:"model_calls"` // always 0
	ProjectionsOut []*UnitProjection `json:"-"`
}

func archiveBaseKey(key string) string {
	if idx := strings.Index(key, "#part="); idx >= 0 {
		return key[:idx]
	}
	return key
}

// ReplayArchiveMonth re-projects and re-settles every archived answer of one YYYY-MM
// month with zero model calls. A missing month is not an error and yields an empty report.
func ReplayArchiveMonth(ctx context.Context, hs *Store, month string, opts ReplayOptions) (*ReplayMonthReport, error) {
	if hs == nil {
		return nil, ErrStoreMissing
	}
	if opts.Processor == nil {
		return nil, ErrProcessorMissing
	}
	if opts.AsOf == "" {
		opts.AsOf = "1970-01-01"
	}
	nowRFC := opts.NowRFC
	if nowRFC == "" {
		nowRFC = opts.AsOf + "T00:00:00Z"
	}
	rep := &ReplayMonthReport{Month: month, ModelCalls: 0, ProjectionsOut: []*UnitProjection{}}

	arch, err := hs.RawArchive()
	if err != nil {
		return nil, err
	}
	var population []*entry.Entry
	if opts.Population != nil {
		pop, perr := opts.Population.SlotPopulation(ctx)
		if perr != nil {
			return nil, perr
		}
		population = pop
	}

	// Index extraction-done markers by archive key so replay reconstructs original
	// queue metadata (Fingerprint, BatchDays, Prompt). Append order means the last
	// marker wins; multi-day batches record all per-day markers by (archiveKey, day).
	doneByArchiveKey := map[string]ExtractDoneRecord{}
	doneByArchiveDay := map[string]map[string]ExtractDoneRecord{}
	_ = hs.ExtractDoneLog().Stream(func(line []byte) error {
		var rec ExtractDoneRecord
		if err := json.Unmarshal(line, &rec); err != nil {
			return nil
		}
		if rec.ArchiveKey != "" {
			doneByArchiveKey[rec.ArchiveKey] = rec
			if doneByArchiveDay[rec.ArchiveKey] == nil {
				doneByArchiveDay[rec.ArchiveKey] = map[string]ExtractDoneRecord{}
			}
			doneByArchiveDay[rec.ArchiveKey][rec.Day] = rec
		}
		return nil
	})

	// Collect monthly raw entries grouped by base unit/batch key, preserving
	// first-appearance order. Within each base key, records are further grouped by
	// part name so multi-part days replay every part together while last-valid-wins
	// deduplication still skips earlier truncated retries of any part.
	type partBucket struct {
		part    string
		records []RawEntry
	}
	type batchGroup struct {
		baseKey   string
		partOrder []string
		byPart    map[string]*partBucket
	}
	groups := make([]*batchGroup, 0)
	idxByBase := map[string]int{}
	err = arch.StreamMonth(month, func(e RawEntry) error {
		rep.RawEntries++
		base := archiveBaseKey(e.Key)
		if base == "" {
			base = e.Chat + "\x00" + e.Day
		}
		idx, ok := idxByBase[base]
		if !ok {
			idx = len(groups)
			idxByBase[base] = idx
			groups = append(groups, &batchGroup{
				baseKey: base,
				byPart:  map[string]*partBucket{},
			})
		}
		g := groups[idx]
		pb, pok := g.byPart[e.Part]
		if !pok {
			pb = &partBucket{part: e.Part}
			g.byPart[e.Part] = pb
			g.partOrder = append(g.partOrder, e.Part)
		}
		pb.records = append(pb.records, e)
		return nil
	})
	if err != nil {
		return rep, err
	}

	popIdx := indexPopulationBySlot(population)
	asOf := asOfDay(opts.AsOf)

	for _, g := range groups {
		parts := make([]BatchPartOutput, 0, len(g.partOrder))
		var firstChosen RawEntry
		answerBytes := 0
		for i, partName := range g.partOrder {
			chosen, serr := selectLastValidRawEntry(g.byPart[partName].records, opts.Processor.ValidateRawAnswer)
			if serr != nil {
				return rep, serr
			}
			if i == 0 {
				firstChosen = chosen
			}
			promptVersion := chosen.Prompt
			if promptVersion == "" {
				if rec, ok := doneByArchiveKey[g.baseKey]; ok {
					promptVersion = rec.Prompt
				}
			}
			parts = append(parts, BatchPartOutput{
				Part:       chosen.Part,
				Prompt:     promptVersion,
				Text:       chosen.Text,
				Provenance: chosen.Provenance,
			})
			answerBytes += len(chosen.Text)
		}

		chat := firstChosen.Chat
		batchDays := append([]string(nil), firstChosen.BatchDays...)
		if len(batchDays) == 0 {
			if rec, ok := doneByArchiveKey[g.baseKey]; ok && len(rec.BatchDays) > 0 {
				batchDays = append([]string(nil), rec.BatchDays...)
			} else if firstChosen.Day != "" {
				batchDays = []string{firstChosen.Day}
			}
		}

		dayInputs := make([]BatchDayInput, 0, len(batchDays))
		for _, d := range batchDays {
			item := QueueItem{Chat: chat, Day: d, Fingerprint: "replay-" + g.baseKey}
			if perDay, ok := doneByArchiveDay[g.baseKey][d]; ok && perDay.Fingerprint != "" {
				item.Chat = perDay.Chat
				item.Day = perDay.Day
				item.Fingerprint = perDay.Fingerprint
			} else if rec, ok := doneByArchiveKey[g.baseKey]; ok && rec.Day == d && rec.Fingerprint != "" {
				item.Chat = rec.Chat
				item.Day = rec.Day
				item.Fingerprint = rec.Fingerprint
			}
			kbDay := KBDay{Chat: item.Chat, Day: item.Day}
			if opts.KB != nil && item.Chat != "" && item.Day != "" {
				if loaded, derr := opts.KB.ReadDay(ctx, item.Chat, item.Day); derr == nil {
					if opts.Privacy.contentActive() {
						loaded.Messages, _ = opts.Privacy.filterMessages(loaded.Messages)
					}
					kbDay = loaded
				} else if !errors.Is(derr, ErrDayNotFound) {
					return rep, derr
				}
			}
			dayInputs = append(dayInputs, BatchDayInput{Item: item, Day: kbDay})
		}

		bres, rerr := opts.Processor.ReplayBatch(ctx, BatchReplayRequest{
			Chat:     chat,
			Days:     dayInputs,
			Parts:    parts,
			Language: opts.Language,
			NowRFC:   nowRFC,
			Privacy:  opts.Privacy,
		})
		if rerr != nil {
			return rep, rerr
		}

		var headItem QueueItem
		if len(dayInputs) > 0 {
			headItem = dayInputs[0].Item
		}
		var batchDaysOut []string
		if len(batchDays) > 1 {
			batchDaysOut = batchDays
		}
		p := &UnitProjection{
			Item:            headItem,
			BatchDays:       batchDaysOut,
			AsOf:            asOf,
			RawAnswer:       firstChosen.Text,
			AnswerBytes:     answerBytes,
			Observations:    bres.Observations,
			Facts:           bres.Facts,
			NonRealFiltered: bres.NonRealFiltered,
			Entries:         bres.Entries,
		}
		settleUnitProjectionWithIndex(p, popIdx, opts.Corrections, asOf, opts.Aliases)
		rep.Projections++
		rep.Entries += len(p.Entries)
		rep.Facts += p.Facts
		rep.Observations += p.Observations
		rep.SlotResults += len(p.SlotResults)
		for _, sr := range p.SlotResults {
			rep.CurrentValues += len(sr.Decision.Current)
			rep.Historical += len(sr.Decision.Historical)
			rep.Dropped += len(sr.Decision.Dropped)
		}
		rep.ProjectionsOut = append(rep.ProjectionsOut, p)
	}
	return rep, nil
}

// selectLastValidRawEntry scans archived records for a single key/part in reverse
// append order and returns the last record accepted by validate. When every record
// is malformed, it returns the last record's validation error.
func selectLastValidRawEntry(records []RawEntry, validate func(string) error) (RawEntry, error) {
	var lastErr error
	for i := len(records) - 1; i >= 0; i-- {
		var err error
		if validate != nil {
			err = validate(records[i].Text)
		} else {
			err = validateBasicJSONObject(records[i].Text)
		}
		if err == nil {
			return records[i], nil
		}
		if lastErr == nil {
			lastErr = err
		}
	}
	if lastErr != nil {
		return RawEntry{}, lastErr
	}
	return RawEntry{}, errors.New("history: no archived records")
}

func validateBasicJSONObject(raw string) error {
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
	end := strings.LastIndexByte(s, '}')
	if start < 0 || end <= start {
		return errors.New("history: archived answer is not a JSON object")
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(s[start:end+1]), &obj); err != nil {
		return err
	}
	return nil
}

// ReplaySettlementAt re-projects and re-settles one archived answer text with
// no model call and no existing population (unit-local settlement).
func ReplaySettlementAt(ctx context.Context, proc BatchProcessor, item QueueItem, day KBDay, rawAnswer, asOf string, corrections []settle.CorrectionEvent, aliases map[string]string) (*UnitProjection, error) {
	if proc == nil {
		return nil, ErrProcessorMissing
	}
	nowRFC := asOf + "T00:00:00Z"
	bres, err := proc.ReplayBatch(ctx, BatchReplayRequest{
		Chat:   item.Chat,
		Days:   []BatchDayInput{{Item: item, Day: day}},
		Parts:  []BatchPartOutput{{Text: rawAnswer}},
		NowRFC: nowRFC,
	})
	if err != nil {
		return nil, err
	}
	p := &UnitProjection{
		Item:            item,
		AsOf:            asOfDay(asOf),
		RawAnswer:       rawAnswer,
		AnswerBytes:     len(rawAnswer),
		Observations:    bres.Observations,
		Facts:           bres.Facts,
		NonRealFiltered: bres.NonRealFiltered,
		Entries:         bres.Entries,
	}
	SettleUnitProjection(p, nil, corrections, asOfDay(asOf), aliases)
	return p, nil
}
