package history

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strings"
	"sync"
)

// HistoryInputVersion labels archives and done markers produced by the shared
// daily extraction pipeline. Legacy rows omit this field and decode empty.
const HistoryInputVersion = "curate-v1"

// Explicit per-day extraction outcome states. Legacy done markers without an
// explicit outcome decode empty and are treated as OutcomeComplete when they
// carry no SkippedRanges.
const (
	OutcomeComplete = "complete"
	OutcomePartial  = "partial"
	OutcomeFailed   = "failed"
)

// archivePartDelimiter is the single canonical separator between a base archive
// key and its chunk part suffix across archive writes, done markers, and replay.
const archivePartDelimiter = "#p="

// SkippedLineRange records a contiguous original KB line range [Start, End]
// within a single day that could not be extracted after bounded line splitting,
// together with its terminal cause ("refused" or "unreadable").
type SkippedLineRange struct {
	Start int    `json:"start"`
	End   int    `json:"end"`
	Cause string `json:"cause"`
}

// ExtractDoneRecord is one durable "extraction complete" marker in
// history/extract-done.jsonl. It is deliberately separate from the queue
// lifecycle (queue.jsonl enqueued/acked/skipped = collection/scheduling
// progress): the done marker records that daily contract extraction for this
// (chat, day, fingerprint) has an archived raw answer and a projection result.
//
// The marker is the history executor's Done-key cache: a later run (or a zero-model rule
// replay) finds it, streams the archived RawEntry back out of the monthly
// gzip archive and re-projects/re-settles without any model call. The queue
// item is Acked only after the pilot/active sink commit succeeds; in shadow
// mode the marker and archive are written but the queue stays pending.
type ExtractDoneRecord struct {
	// Key is QueueKey(Chat, Day, Fingerprint), the stable Done identity.
	Key         string `json:"key"`
	Chat        string `json:"chat"`
	Day         string `json:"day"`
	Fingerprint string `json:"fingerprint"`
	Batch       string `json:"batch,omitempty"`
	// Mode is the executor mode that produced the marker (shadow|pilot|active).
	Mode string `json:"mode"`
	// Prompt is the daily contract prompt version used for the extraction this
	// marker records. Optional/omitempty so pre-E2 markers decode empty.
	Prompt string `json:"prompt,omitempty"`
	At     string `json:"at"`
	// Month is the YYYY-MM archive month.
	Month string `json:"month"`
	// ArchiveKey is RawEntry.Key inside the monthly archive.
	ArchiveKey      string `json:"archive_key"`
	AnswerBytes     int    `json:"answer_bytes"`
	Observations    int    `json:"observations"`
	NonRealFiltered int    `json:"non_real_filtered,omitempty"`
	Entries         int    `json:"entries"`
	Slots           int    `json:"slots"`
	// ModelCalls is 1 for a fresh extraction, 0 when the marker was satisfied
	// from an archived answer (replay).
	ModelCalls int  `json:"model_calls"`
	Replayed   bool `json:"replayed,omitempty"`
	// PrivacyGuard is a hash of the privacy-keyword/blocked-sender lists used
	// for a fresh filtered extraction. Empty marks a legacy or unfiltered
	// answer. It contains no configured words and lets a later round distinguish
	// a safe filtered archive from one that may include now-excluded text.
	PrivacyGuard string `json:"privacy_guard,omitempty"`
	// Facts counts verified facts extracted from the answer. Optional/omitempty
	// so pre-unification markers decode with zero.
	Facts int `json:"facts,omitempty"`
	// BatchDays lists the sorted natural calendar days packed into the shared
	// archive entry when multi-day packing merged more than one day.
	BatchDays []string `json:"batch_days,omitempty"`
	// Parts lists the archive keys of chunked parts when a large single day was
	// split by dailyParts or bounded line-level retries. Empty for single-part rows.
	Parts []string `json:"parts,omitempty"`
	// InputVersion identifies the input assembly format ("curate-v1" for the
	// shared daily pipeline; empty for legacy pre-unification rows).
	InputVersion string `json:"input_version,omitempty"`
	// Outcome explicitly distinguishes complete vs partial extraction results.
	// Empty decodes as OutcomeComplete unless SkippedRanges is non-empty.
	Outcome string `json:"outcome,omitempty"`
	// SkippedRanges records original KB line ranges skipped due to refusal or
	// unreadable model replies during single-day bounded splitting.
	SkippedRanges []SkippedLineRange `json:"skipped_ranges,omitempty"`
}

// EffectiveOutcome returns the normalized outcome state for r.
func (r ExtractDoneRecord) EffectiveOutcome() string {
	switch strings.TrimSpace(r.Outcome) {
	case OutcomePartial:
		return OutcomePartial
	case OutcomeFailed:
		return OutcomeFailed
	}
	if len(r.SkippedRanges) > 0 {
		return OutcomePartial
	}
	return OutcomeComplete
}

// ExtractDoneStore is the append-only extraction-done log with a folded
// latest-per-key index. Like TypedQueue it reloads when the file changes
// externally and serializes appends through the underlying log mutex.
type ExtractDoneStore struct {
	log *AppendOnlyLog
	mu  sync.Mutex

	cache   map[string]ExtractDoneRecord
	cacheOK bool
}

// NewExtractDoneStore wraps an extract-done.jsonl log.
func NewExtractDoneStore(log *AppendOnlyLog) *ExtractDoneStore {
	return &ExtractDoneStore{log: log}
}

// ExtractDoneLog returns the Store's extraction-done log primitive.
func (s *Store) ExtractDoneLog() *AppendOnlyLog {
	return NewAppendOnlyLog(s.Path("extract-done.jsonl"))
}

// ExtractDone opens the cached-style done store for the Store. A fresh store
// per run is fine: the log is durable and the index is rebuilt on first use.
func (s *Store) ExtractDone() *ExtractDoneStore {
	return NewExtractDoneStore(s.ExtractDoneLog())
}

// Append persists one done marker and updates the folded index.
func (d *ExtractDoneStore) Append(rec ExtractDoneRecord) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if rec.Key == "" {
		rec.Key = QueueKey(rec.Chat, rec.Day, rec.Fingerprint)
	}
	if err := d.log.AppendJSON(rec); err != nil {
		return err
	}
	if d.cache == nil {
		d.cache = map[string]ExtractDoneRecord{}
	}
	d.cache[rec.Key] = rec
	d.cacheOK = true
	return nil
}

// loadLocked folds the whole log into the latest record per key.
func (d *ExtractDoneStore) loadLocked() error {
	if d.cacheOK {
		return nil
	}
	d.cache = map[string]ExtractDoneRecord{}
	err := d.log.Stream(func(line []byte) error {
		var rec ExtractDoneRecord
		if err := json.Unmarshal(line, &rec); err != nil {
			// A torn tail is repaired by the caller's RepairTornTail pass; a
			// single unreadable line must not hide every done marker.
			return nil
		}
		if rec.Key == "" {
			rec.Key = QueueKey(rec.Chat, rec.Day, rec.Fingerprint)
		}
		d.cache[rec.Key] = rec
		return nil
	})
	if err != nil {
		return err
	}
	d.cacheOK = true
	return nil
}

// Latest returns the newest done marker for a queue identity. The boolean is
// false when the unit has no extraction marker yet.
func (d *ExtractDoneStore) Latest(chat, day, fingerprint string) (ExtractDoneRecord, bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.loadLocked(); err != nil {
		return ExtractDoneRecord{}, false, err
	}
	rec, ok := d.cache[QueueKey(chat, day, fingerprint)]
	return rec, ok, nil
}

// Has reports whether a done marker exists for the key.
func (d *ExtractDoneStore) Has(key string) (bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.loadLocked(); err != nil {
		return false, err
	}
	_, ok := d.cache[key]
	return ok, nil
}

// Count returns the number of distinct done keys (not log lines).
func (d *ExtractDoneStore) Count() (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.loadLocked(); err != nil {
		return 0, err
	}
	return len(d.cache), nil
}

// Keys returns the sorted distinct done keys (deterministic for reports).
func (d *ExtractDoneStore) Keys() ([]string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.loadLocked(); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(d.cache))
	for k := range d.cache {
		out = append(out, k)
	}
	sort.Strings(out)
	return out, nil
}

// RepairTornTail self-heals a partial final append.
func (d *ExtractDoneStore) RepairTornTail() (bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	repaired, err := d.log.RepairTornTail()
	d.cacheOK = false
	d.cache = nil
	return repaired, err
}

// ArchiveKeyFor builds the deterministic RawEntry.Key for one queue unit.
// The key is a JSON field only (never a filesystem path), so chat ids with
// separators are safe.
func ArchiveKeyFor(chat, day, fingerprint string) string {
	fp := strings.TrimSpace(fingerprint)
	if len(fp) > 16 {
		fp = fp[:16]
	}
	return "h3/" + chat + "/" + day + "#" + fp
}

// BatchFingerprint computes a deterministic content fingerprint for one or more
// sorted days in a packed chat batch. For a single day it returns that day's
// own fingerprint unchanged so single-day keys stay identical to the legacy format.
func BatchFingerprint(items []QueueItem) string {
	if len(items) == 0 {
		return ""
	}
	if len(items) == 1 {
		return strings.TrimSpace(items[0].Fingerprint)
	}
	cp := make([]QueueItem, len(items))
	copy(cp, items)
	sort.Slice(cp, func(i, j int) bool {
		if cp[i].Day != cp[j].Day {
			return cp[i].Day < cp[j].Day
		}
		return cp[i].Fingerprint < cp[j].Fingerprint
	})
	h := sha256.New()
	for _, it := range cp {
		_, _ = h.Write([]byte(it.Day))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(strings.TrimSpace(it.Fingerprint)))
		_, _ = h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// ArchiveKeyForBatch builds the deterministic RawEntry.Key for a 1..m day batch.
// A single-day batch returns the exact legacy ArchiveKeyFor(chat, day, fp) format.
func ArchiveKeyForBatch(chat string, days []string, batchFP string) string {
	if len(days) == 0 {
		return ArchiveKeyFor(chat, "", batchFP)
	}
	if len(days) == 1 {
		return ArchiveKeyFor(chat, days[0], batchFP)
	}
	cp := append([]string(nil), days...)
	sort.Strings(cp)
	fp := strings.TrimSpace(batchFP)
	if len(fp) > 16 {
		fp = fp[:16]
	}
	return "h3/" + chat + "/" + cp[0] + ".." + cp[len(cp)-1] + "#" + fp
}

// ArchivePartKey builds the deterministic RawEntry.Key for one chunk part of an
// archive entry. An empty part returns baseKey unchanged.
func ArchivePartKey(baseKey, part string) string {
	p := strings.TrimSpace(part)
	if p == "" {
		return baseKey
	}
	return baseKey + archivePartDelimiter + p
}

// ParseArchivePartKey splits a RawEntry.Key written by ArchivePartKey back into
// its base archive key and part suffix. Keys without a part suffix return
// (key, "", false).
func ParseArchivePartKey(key string) (baseKey, part string, hasPart bool) {
	idx := strings.Index(key, archivePartDelimiter)
	if idx < 0 {
		return key, "", false
	}
	return key[:idx], key[idx+len(archivePartDelimiter):], true
}

// ArchiveBaseKey returns the base unit/batch archive key with any chunk part
// suffix removed.
func ArchiveBaseKey(key string) string {
	base, _, _ := ParseArchivePartKey(key)
	return base
}

// PartialRecords returns all latest ExtractDoneRecords whose effective outcome
// is OutcomePartial, sorted by key for deterministic operator reporting.
func (d *ExtractDoneStore) PartialRecords() ([]ExtractDoneRecord, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.loadLocked(); err != nil {
		return nil, err
	}
	var out []ExtractDoneRecord
	for _, rec := range d.cache {
		if rec.EffectiveOutcome() == OutcomePartial {
			out = append(out, rec)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}
