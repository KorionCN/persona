package history

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/kbsrc"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/model"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/norm"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/provenance"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/schema"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/settle"
)

// History-lane executor for the unified daily extraction pipeline. It consumes
// the queue/sidecar infrastructure (TypedQueue, MonthlyRawArchive, day
// fingerprints), applies structural admission (chat kind, owner speech in groups,
// visible body length), packs consecutive days of the same chat into one daily
// extraction batch (single-day is the 1-day special case), enforces dual rate
// limits (concurrency <=2, RPM <=8), the 240 MiB memory yield and daily-lane
// yield signal, runs bounded date-bisect retries before line-level splitting or
// skipping, delegates extraction/verification/replay to BatchProcessor (the
// shared daily pipeline in internal/curate), settles via internal/settle, and
// keeps per-day extraction-done markers strictly separate from queue acks.

const (
	HistoryCheckpointInterval    = 5 * time.Minute
	HistoryMaxPendingCommitBytes = int64(4 << 20)
	historyCheckpointStopReason  = "checkpoint_save_failed"
)

func historyCheckpointDue(now, lastAttempt time.Time, pendingBytes int64, force bool) bool {
	if force || pendingBytes >= HistoryMaxPendingCommitBytes {
		return true
	}
	return !lastAttempt.IsZero() && now.Sub(lastAttempt) >= HistoryCheckpointInterval
}

// RunMode is the safe operating mode of one executor run.
type RunMode string

const (
	ModeShadow RunMode = "shadow"
	ModePilot  RunMode = "pilot"
	ModeActive RunMode = "active"
)

// NormalizeRunMode canonicalizes a mode string; unknown values safely default to shadow.
func NormalizeRunMode(s string) RunMode {
	switch RunMode(strings.ToLower(strings.TrimSpace(s))) {
	case ModePilot:
		return ModePilot
	case ModeActive:
		return ModeActive
	case ModeShadow:
		return ModeShadow
	default:
		return ModeShadow
	}
}

// ExecConfig tunes one RunExecute round.
type ExecConfig struct {
	Mode RunMode

	Now   func() time.Time
	Sleep SleepFunc

	MaxConcurrency int
	MaxRPM         int

	MemoryYieldMiB int64
	MemorySample   MemorySampler

	MaxUnitsPerRun int
	Horizon        string
	RankScanLimit  int

	Sources []string

	PrivacyKeywords []string
	BlockChats      []string
	BlockSenders    []string

	// Admission configures structural admission (bot chats, zero-owner groups,
	// short fragments) using only chat kind, owner speech presence and body length.
	Admission StructuralAdmissionConfig

	// Same-chat multi-day packing parameters (defaults: 8000 body tokens, 90d span).
	PackTargetBodyTokens int
	PackMaxSpanDays      int
	// MaxLineSplitDepth bounds single-day line-level retries on unreadable output.
	MaxLineSplitDepth int

	PilotMonths []string
	PilotChats  []string

	EventPriorityEnabled bool
	Language             string

	InWindow    func(now time.Time) bool
	YieldCheck  YieldFunc
	VacantSlots func() map[string]bool

	Corrections []settle.CorrectionEvent
	Aliases     map[string]string

	// Ports.
	Processor  BatchProcessor
	Sink       HistorySink
	Population SlotPopulationProvider
	Model      ContractCaller

	Logf func(format string, args ...any)
}

// DefaultExecConfig returns the engine config with the locked safe defaults.
func DefaultExecConfig() ExecConfig {
	return ExecConfig{
		Mode:                 ModeShadow,
		MaxConcurrency:       DefaultExecConcurrency,
		MaxRPM:               DefaultExecRPM,
		MemoryYieldMiB:       DefaultMemoryYieldMiB,
		MaxUnitsPerRun:       60,
		PackTargetBodyTokens: DefaultPackTargetBodyTokens,
		PackMaxSpanDays:      DefaultPackMaxSpanDays,
		EventPriorityEnabled: true,
		Language:             "en",
		Now:                  time.Now,
		Sleep:                realSleep,
		Logf:                 func(string, ...any) {},
	}
}

func (c ExecConfig) withDefaults() ExecConfig {
	if c.Mode == "" {
		c.Mode = ModeShadow
	}
	c.Mode = NormalizeRunMode(string(c.Mode))
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.MaxConcurrency <= 0 {
		c.MaxConcurrency = DefaultExecConcurrency
	}
	if c.MaxRPM <= 0 {
		c.MaxRPM = DefaultExecRPM
	}
	if c.MemoryYieldMiB <= 0 {
		c.MemoryYieldMiB = DefaultMemoryYieldMiB
	}
	if c.MaxUnitsPerRun <= 0 {
		c.MaxUnitsPerRun = 60
	}
	if c.RankScanLimit <= 0 {
		c.RankScanLimit = max(c.MaxUnitsPerRun*8, 500)
	}
	if c.PackTargetBodyTokens <= 0 {
		c.PackTargetBodyTokens = DefaultPackTargetBodyTokens
	}
	if c.PackMaxSpanDays <= 0 {
		c.PackMaxSpanDays = DefaultPackMaxSpanDays
	}
	if c.Language == "" {
		c.Language = "en"
	}
	if c.Logf == nil {
		c.Logf = func(string, ...any) {}
	}
	return c
}

// ExecDeps are the injected dependencies of RunExecute.
type ExecDeps struct {
	Store  *Store
	KB     KBReader
	Queue  *TypedQueue
	Config ExecConfig
}

// UnitOutcome is the per-unit result recorded in ExecReport.
type UnitOutcome struct {
	Chat          string             `json:"chat"`
	Day           string             `json:"day"`
	Fingerprint   string             `json:"fingerprint"`
	Key           string             `json:"key"`
	Tier          int                `json:"tier"`
	Status        string             `json:"status"`            // processed | partial | replayed | shadow | yielded | error | skipped
	Outcome       string             `json:"outcome,omitempty"` // complete | partial | failed
	SkippedRanges []SkippedLineRange `json:"skipped_ranges,omitempty"`
	Replayed      bool               `json:"replayed,omitempty"`
	ModelCalls    int                `json:"model_calls"`
	Entries       int                `json:"entries"`
	Facts         int                `json:"facts,omitempty"`
	Slots         int                `json:"slots"`
	Current       int                `json:"current_values"`
	Historical    int                `json:"historical_values"`
	Acked         bool               `json:"acked"`
	Reason        string             `json:"reason,omitempty"`
	Error         string             `json:"error,omitempty"`
}

// ExecReport is the structured, deterministic outcome of one executor round.
type ExecReport struct {
	StartedAt  string `json:"started_at"`
	FinishedAt string `json:"finished_at,omitempty"`
	Mode       string `json:"mode"`

	QueueTailRepaired bool `json:"queue_tail_repaired"`
	DoneTailRepaired  bool `json:"done_tail_repaired"`
	DeferredWindow    bool `json:"deferred_window"`

	BaselineHistoryItems    int `json:"baseline_history_items"`
	ExcludedBySource        int `json:"excluded_by_source"`
	ExcludedByBlockedChat   int `json:"excluded_by_blocked_chat,omitempty"`
	ExcludedByChatMetaError int `json:"excluded_by_chat_meta_error,omitempty"`
	SkippedByPrivacy        int `json:"skipped_by_privacy,omitempty"`
	SkippedUnsafeArchive    int `json:"skipped_unsafe_archive,omitempty"`
	SkippedByRefusal        int `json:"skipped_by_refusal,omitempty"`
	SkippedDayNotFound      int `json:"skipped_day_not_found,omitempty"`
	SkippedStructural       int `json:"skipped_structural,omitempty"`
	SkippedUnreadable       int `json:"skipped_unreadable,omitempty"`
	Scanned                 int `json:"scanned"`
	Planned                 int `json:"planned"`
	BatchesPacked           int `json:"batches_packed,omitempty"`
	BisectRetries           int `json:"bisect_retries,omitempty"`
	Processed               int `json:"processed"`
	Partial                 int `json:"partial,omitempty"`
	Committed               int `json:"committed"`
	Shadow                  int `json:"shadow"`
	Replayed                int `json:"replayed"`
	ModelCalls              int `json:"model_calls"`
	Archived                int `json:"archived"`
	DoneMarked              int `json:"done_marked"`
	EntriesProduced         int `json:"entries_produced"`
	FactsProduced           int `json:"facts_produced,omitempty"`
	SlotResults             int `json:"slot_results"`
	CurrentValues           int `json:"current_values"`
	HistoricalValues        int `json:"historical_values"`
	Acked                   int `json:"acked"`
	CheckpointSaves         int `json:"checkpoint_saves"`
	CheckpointFlushFailures int `json:"checkpoint_flush_failures"`
	CurrentEraSkipped       int `json:"current_era_skipped"`

	Yielded       bool   `json:"yielded"`
	YieldReason   string `json:"yield_reason,omitempty"`
	MemoryPeakMiB int64  `json:"memory_peak_mib"`
	MemoryYields  int    `json:"memory_yields"`

	Outcomes []UnitOutcome `json:"outcomes"`
	Errors   []string      `json:"errors,omitempty"`
}

// HistorySink persists one processed unit or batch projection.
type HistorySink interface {
	CommitHistoryUnit(ctx context.Context, p *UnitProjection, mode RunMode) error
	FlushHistory() (saved bool, err error)
	PendingHistoryBytes() int64
	NeedsHistoryPublish() bool
}

// SlotPopulationProvider supplies existing entries that settle alongside a new unit.
type SlotPopulationProvider interface {
	SlotPopulation(ctx context.Context) ([]*entry.Entry, error)
}

// SourceAllowed reports whether source is covered by a lane source allow-list.
func SourceAllowed(sources []string, source string) bool {
	if len(sources) == 0 {
		return true
	}
	source = strings.TrimSpace(source)
	for _, raw := range sources {
		pattern := strings.TrimSpace(raw)
		if pattern == "*" {
			return true
		}
		if source != "" && pattern != "" && strings.EqualFold(pattern, source) {
			return true
		}
	}
	return false
}

func filterSourceScope(items []QueueItem, sources []string) ([]QueueItem, int) {
	if len(sources) == 0 {
		return items, 0
	}
	out := make([]QueueItem, 0, len(items))
	excluded := 0
	for _, it := range items {
		if SourceAllowed(sources, it.Source) {
			out = append(out, it)
		} else {
			excluded++
		}
	}
	return out, excluded
}

// FilterExecutionScope applies the source allow-list first and then the pilot month/chat scope.
func FilterExecutionScope(items []QueueItem, cfg ExecConfig) ([]QueueItem, int) {
	sourceKept, excluded := filterSourceScope(items, cfg.Sources)
	return filterPilotScope(sourceKept, cfg), excluded
}

func filterPilotScope(items []QueueItem, cfg ExecConfig) []QueueItem {
	if cfg.Mode != ModePilot || (len(cfg.PilotMonths) == 0 && len(cfg.PilotChats) == 0) {
		return items
	}
	months := map[string]bool{}
	for _, m := range cfg.PilotMonths {
		months[strings.TrimSpace(m)] = true
	}
	chats := map[string]bool{}
	for _, c := range cfg.PilotChats {
		chats[strings.TrimSpace(c)] = true
	}
	out := make([]QueueItem, 0, len(items))
	for _, it := range items {
		if len(months) > 0 && !months[it.Day[:min(7, len(it.Day))]] {
			continue
		}
		if len(chats) > 0 && !chats[it.Chat] {
			continue
		}
		out = append(out, it)
	}
	return out
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

type execJob struct {
	replay *replayBatchJob
	fresh  *PackedBatch
}

type replayBatchJob struct {
	chat          string
	month         string
	archiveKey    string
	batchDays     []string
	parts         []BatchPartOutput
	items         []RankedQueueItem
	doneRecs      map[string]ExtractDoneRecord // QueueKey -> ExtractDoneRecord
	dayByDate     map[string]KBDay
	privacy       InputPrivacy
	answerBytes   int
	skippedRanges []SkippedLineRange
}

// isContentIsolatableError reports whether err is caused by batch content or
// input size (refusal, unreadable model output, or context/input length overflow)
// so date-bisection can isolate the offending day. Transient failures (429/rate
// limit, 5xx, network errors, timeouts, ErrUnavailable, ErrPaused, context
// cancellation) return false so the batch stops without bisecting and stays pending.
func isContentIsolatableError(err error) bool {
	if err == nil {
		return false
	}
	if _, ok := model.SplitCauseOf(err); ok {
		return true
	}
	if errors.Is(err, model.ErrUnavailable) || errors.Is(err, model.ErrPaused) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, needle := range []string{
		"context_length_exceeded",
		"context length exceeded",
		"maximum context length",
		"prompt is too long",
		"input is too long",
		"too many tokens",
		"token limit",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

// RunExecute runs one history executor round.
func RunExecute(ctx context.Context, deps ExecDeps) (*ExecReport, error) {
	if deps.Store == nil {
		return nil, errors.New("history: RunExecute requires a Store")
	}
	if deps.KB == nil {
		return nil, errors.New("history: RunExecute requires a KBReader")
	}
	cfg := deps.Config.withDefaults()
	now := cfg.Now()
	nowRFC := now.UTC().Format(time.RFC3339Nano)
	guardID := privacyGuardID(cfg.PrivacyKeywords, cfg.BlockSenders)
	rep := &ExecReport{
		StartedAt: nowRFC,
		Mode:      string(cfg.Mode),
		Outcomes:  []UnitOutcome{},
		Errors:    []string{},
	}
	logf := cfg.Logf
	var errMu sync.Mutex
	addError := func(format string, args ...any) {
		msg := fmt.Sprintf(format, args...)
		errMu.Lock()
		rep.Errors = append(rep.Errors, msg)
		errMu.Unlock()
		logf("history executor: %s", msg)
	}
	var committedUnits atomic.Int64
	finish := func() *ExecReport {
		rep.FinishedAt = cfg.Now().UTC().Format(time.RFC3339Nano)
		summary := LastRoundSummary{
			StartedAt:               rep.StartedAt,
			FinishedAt:              rep.FinishedAt,
			Mode:                    rep.Mode,
			EffectiveMemoryYieldMiB: cfg.MemoryYieldMiB,
			MemoryPeakMiB:           rep.MemoryPeakMiB,
			DeferredWindow:          rep.DeferredWindow,
			Yielded:                 rep.Yielded,
			YieldReason:             safeLastRoundYieldReason(rep.YieldReason),
			ExcludedBySource:        rep.ExcludedBySource,
			ExcludedByBlockedChat:   rep.ExcludedByBlockedChat,
			ExcludedByChatMetaError: rep.ExcludedByChatMetaError,
			SkippedByPrivacy:        rep.SkippedByPrivacy,
			SkippedUnsafeArchive:    rep.SkippedUnsafeArchive,
			Processed:               rep.Processed,
			Partial:                 rep.Partial,
			Replayed:                rep.Replayed,
			ModelCalls:              rep.ModelCalls,
			Committed:               int(committedUnits.Load()),
			ErrorCount:              len(rep.Errors),
		}
		if werr := writeLastRound(deps.Store, summary); werr != nil {
			addError("write last-round summary: %v", werr)
		}
		return rep
	}

	queue := deps.Queue
	if queue == nil {
		queue = deps.Store.TypedQueue()
	}
	done := deps.Store.ExtractDone()
	fpCache := NewDayFPCache(deps.Store)
	refusalSkipStore := deps.Store.RefusalSkips()
	refusalSkipsLoaded := false
	if _, serr := refusalSkipStore.RepairTornTail(); serr != nil {
		addError("repair refusal skip tail: %v", serr)
	}
	if serr := refusalSkipStore.Load(); serr != nil {
		addError("load refusal skip markers: %v", serr)
	} else {
		refusalSkipsLoaded = true
	}
	privacySkipStore := deps.Store.PrivacySkips()
	privacySkipsLoaded := false
	if guardID != "" {
		if _, serr := privacySkipStore.RepairTornTail(); serr != nil {
			addError("repair privacy skip tail: %v", serr)
		}
		if serr := privacySkipStore.Load(); serr != nil {
			addError("load privacy skip markers: %v", serr)
		} else {
			privacySkipsLoaded = true
		}
	}

	if repaired, err := queue.RepairTornTail(); err != nil {
		return finish(), fmt.Errorf("repair queue tail: %w", err)
	} else {
		rep.QueueTailRepaired = repaired
	}
	if repaired, err := done.RepairTornTail(); err != nil {
		return finish(), fmt.Errorf("repair extract-done tail: %w", err)
	} else {
		rep.DoneTailRepaired = repaired
	}

	if validHorizon(cfg.Horizon) {
		skipped, serr := queue.SkipPendingEra(EraCurrent, SkipReasonCurrentEra)
		if serr != nil {
			return finish(), fmt.Errorf("skip current-era queue items: %w", serr)
		}
		rep.CurrentEraSkipped = skipped
		if skipped > 0 {
			logf("history queue: skipped %d pending current-era item(s), reason=%s", skipped, SkipReasonCurrentEra)
		}
	}
	if compacted, kept, cerr := queue.CompactIfNeeded(); cerr != nil {
		addError("automatic queue compaction: %v", cerr)
	} else if compacted {
		logf("history queue: compacted to %d pending item(s)", kept)
	}

	if cfg.InWindow != nil && !cfg.InWindow(now) {
		rep.DeferredWindow = true
		logf("history executor: outside execution window; deferring")
		return finish(), nil
	}

	guard := NewMemoryGuard(cfg.MemoryYieldMiB, cfg.MemorySample)
	if yield, miB := guard.ShouldYield(); yield {
		rep.Yielded = true
		rep.YieldReason = "memory_pressure"
		rep.MemoryPeakMiB = miB
		rep.MemoryYields = 1
		logf("history executor: resident memory %d MiB > %d; yielding before run", miB, guard.Threshold())
		return finish(), nil
	} else {
		rep.MemoryPeakMiB = miB
	}

	ys := &yieldState{}
	if cfg.YieldCheck != nil {
		if y, reason := cfg.YieldCheck(ctx); y {
			rep.Yielded = true
			rep.YieldReason = reason
			return finish(), nil
		}
	}

	if cfg.Mode != ModeShadow && cfg.Sink != nil && cfg.Sink.PendingHistoryBytes() >= HistoryMaxPendingCommitBytes {
		saved, ferr := cfg.Sink.FlushHistory()
		if saved {
			rep.CheckpointSaves++
		}
		if ferr != nil {
			rep.CheckpointFlushFailures++
			addError("history checkpoint retry at round start: %v", ferr)
			rep.Yielded = true
			rep.YieldReason = historyCheckpointStopReason
			return finish(), nil
		}
	}

	pending, err := queue.Pending()
	if err != nil {
		return finish(), fmt.Errorf("load pending queue: %w", err)
	}
	historyItems := make([]QueueItem, 0, len(pending))
	for _, it := range pending {
		if it.Era == EraHistory {
			historyItems = append(historyItems, it)
		}
	}
	rep.BaselineHistoryItems = len(historyItems)
	scoped, excludedBySource := FilterExecutionScope(historyItems, cfg)
	rep.ExcludedBySource = excludedBySource

	chatNames := newChatNameResolver(deps.KB)
	scoped, excludedByBlockedChat, excludedByChatMetaError := filterBlockedChats(ctx, scoped, cfg.BlockChats, chatNames)
	rep.ExcludedByBlockedChat = excludedByBlockedChat
	rep.ExcludedByChatMetaError = excludedByChatMetaError
	if excludedByBlockedChat > 0 {
		logf("history executor: excluded %d pending item(s) from blocked chats", excludedByBlockedChat)
	}
	if excludedByChatMetaError > 0 {
		logf("history executor: excluded %d pending item(s) because blocked-chat metadata was unavailable", excludedByChatMetaError)
	}

	if guardID != "" && privacySkipsLoaded {
		kept := make([]QueueItem, 0, len(scoped))
		for _, it := range scoped {
			key := QueueKey(it.Chat, it.Day, it.Fingerprint)
			if rec, ok := privacySkipStore.Match(key, guardID); ok {
				if rec.Reason == skipReasonUnsafeArchivedAnswer {
					rep.SkippedUnsafeArchive++
				} else {
					rep.SkippedByPrivacy++
				}
				continue
			}
			kept = append(kept, it)
		}
		scoped = kept
	}
	if refusalSkipsLoaded {
		kept := make([]QueueItem, 0, len(scoped))
		for _, it := range scoped {
			key := QueueKey(it.Chat, it.Day, it.Fingerprint)
			if refusalSkipStore.Has(key) {
				rep.SkippedByRefusal++
				if aerr := queue.Ack(it); aerr != nil {
					addError("ack previously refused queue item %s: %v", key, aerr)
				}
				continue
			}
			kept = append(kept, it)
		}
		scoped = kept
	}

	eligible := scoped
	if cfg.Mode == ModeShadow {
		filtered := make([]QueueItem, 0, len(scoped))
		for _, it := range scoped {
			has, herr := done.Has(QueueKey(it.Chat, it.Day, it.Fingerprint))
			if herr != nil {
				addError("done filter %s: %v", it.Chat, herr)
				filtered = append(filtered, it)
				continue
			}
			if !has {
				filtered = append(filtered, it)
			}
		}
		eligible = filtered
	}

	// Planning scan: bounded window, releasing each day immediately after scoring.
	scanWindow := eligible
	if len(scanWindow) > cfg.RankScanLimit {
		scanWindow = scanWindow[:cfg.RankScanLimit]
	}
	rep.Scanned = len(scanWindow)
	signals := make(map[string]QueuePrioritySignal, len(scanWindow))
	inputPrivacy := InputPrivacy{
		Keywords:     cfg.PrivacyKeywords,
		BlockSenders: cfg.BlockSenders,
	}
	policySkipped := make(map[string]bool)
	scanPrivacySkips := 0
	scanUnsafeArchiveSkips := 0
	scanDayNotFoundSkips := 0
	scanStructuralSkips := 0
	recordSkip := func(it QueueItem, reason string) {
		if guardID == "" {
			return
		}
		if werr := privacySkipStore.Append(PrivacySkipRecord{
			Key: QueueKey(it.Chat, it.Day, it.Fingerprint), Guard: guardID,
			Reason: reason, At: nowRFC,
		}); werr != nil {
			addError("write privacy skip marker: %v", werr)
		}
	}
	skipMissingDay := func(it QueueItem) {
		if serr := queue.Skip(it, SkipReasonDayNotFound); serr != nil {
			addError("skip missing day %s/%s: %v", it.Chat, it.Day, serr)
		}
		// Clear dayfp so reappearance (e.g. timezone rezone, even with the same
		// content fingerprint) re-enqueues and processes the day once.
		if cerr := fpCache.Clear(it.Chat, it.Day, cfg.Now()); cerr != nil {
			addError("clear dayfp for missing day %s/%s: %v", it.Chat, it.Day, cerr)
		}
	}

	for _, it := range scanWindow {
		key := QueueKey(it.Chat, it.Day, it.Fingerprint)
		day, derr := deps.KB.ReadDay(ctx, it.Chat, it.Day)
		if derr != nil {
			if errors.Is(derr, ErrDayNotFound) {
				skipMissingDay(it)
				policySkipped[key] = true
				scanDayNotFoundSkips++
				continue
			}
			addError("scan day for priority %s/%s: %v", it.Chat, it.Day, derr)
			signals[key] = QueuePrioritySignal{}
			continue
		}
		messages := day.Messages
		if inputPrivacy.contentActive() {
			var removedLines int
			messages, removedLines = inputPrivacy.filterMessages(messages)
			if !dayHasVisibleText(messages) {
				recordSkip(it, skipReasonPrivacyNoVisibleLines)
				policySkipped[key] = true
				scanPrivacySkips++
				continue
			}
			chatPrivate, _ := inputPrivacy.privateChatIdentity(it.Chat)
			if removedLines > 0 || chatPrivate {
				rec, has, lerr := done.Latest(it.Chat, it.Day, it.Fingerprint)
				if lerr != nil {
					addError("done lookup during privacy scan %s: %v", key, lerr)
				} else if has && rec.PrivacyGuard != guardID {
					recordSkip(it, skipReasonUnsafeArchivedAnswer)
					policySkipped[key] = true
					scanUnsafeArchiveSkips++
					continue
				}
			}
		}
		// Per-day structural pre-filter excludes bot chats and zero-owner groups
		// immediately so zero-owner group days never pack with other days. Short-
		// fragment byte thresholds are applied after same-chat multi-day packing so
		// consecutive short DM days can combine before checking the threshold.
		if !cfg.Admission.Disabled {
			hasDone, _ := done.Has(key)
			if !hasDone {
				kind := chatNames.kind(ctx, it.Chat)
				if admit, reason := AdmitDayStructuralPrePack(kind, KBDay{Day: it.Day, Messages: messages}, cfg.Admission); !admit {
					if serr := queue.Skip(it, reason); serr != nil {
						addError("skip structurally excluded item %s: %v", key, serr)
					}
					policySkipped[key] = true
					scanStructuralSkips++
					continue
				}
			}
		}
		text := strings.Join(CanonicalDayLines(messages), "\n")
		sig := ScanEventSignals(text)
		ps := QueuePrioritySignal{
			CorrectionConflict: ScanCorrectionConflict(text),
			EventHits:          sig.HitCount,
		}
		if cfg.VacantSlots != nil {
			ps.CoreSlotVacancy = UnitCoreVacancy(text, cfg.VacantSlots())
		}
		signals[key] = ps
	}

	rankWindow := scanWindow
	if len(policySkipped) > 0 {
		rankWindow = make([]QueueItem, 0, len(scanWindow)-len(policySkipped))
		for _, it := range scanWindow {
			if !policySkipped[QueueKey(it.Chat, it.Day, it.Fingerprint)] {
				rankWindow = append(rankWindow, it)
			}
		}
	}
	signalFn := func(it QueueItem) QueuePrioritySignal {
		if s, ok := signals[QueueKey(it.Chat, it.Day, it.Fingerprint)]; ok {
			return s
		}
		return QueuePrioritySignal{}
	}
	ranked := RankQueueDetailed(rankWindow, signalFn, cfg.EventPriorityEnabled)
	rep.SkippedByPrivacy += scanPrivacySkips
	rep.SkippedUnsafeArchive += scanUnsafeArchiveSkips
	rep.SkippedDayNotFound += scanDayNotFoundSkips
	rep.SkippedStructural += scanStructuralSkips
	if len(ranked) > cfg.MaxUnitsPerRun {
		ranked = ranked[:cfg.MaxUnitsPerRun]
	}
	rep.Planned = len(ranked)
	if len(ranked) == 0 {
		return finish(), nil
	}

	// Partition planned units into zero-model replay jobs and fresh same-chat packed
	// batches. Each planned day (<= MaxUnitsPerRun) is loaded once here.
	var validator func(string) error
	if cfg.Processor != nil {
		validator = cfg.Processor.ValidateRawAnswer
	}
	var (
		replayOrder []*replayBatchJob
		replayByKey = map[string]*replayBatchJob{}
		freshDays   []PackedDay
		preOutcomes []UnitOutcome
	)
	for _, r := range ranked {
		it := r.Item
		key := QueueKey(it.Chat, it.Day, it.Fingerprint)
		oc := UnitOutcome{
			Chat: it.Chat, Day: it.Day, Fingerprint: it.Fingerprint,
			Key: key, Tier: int(r.Tier),
		}
		day, derr := deps.KB.ReadDay(ctx, it.Chat, it.Day)
		if derr != nil {
			if errors.Is(derr, ErrDayNotFound) {
				skipMissingDay(it)
				rep.SkippedDayNotFound++
				oc.Status = "skipped"
				oc.Reason = SkipReasonDayNotFound
				preOutcomes = append(preOutcomes, oc)
				continue
			}
			oc.Status = "error"
			oc.Error = derr.Error()
			preOutcomes = append(preOutcomes, oc)
			continue
		}
		privacy := inputPrivacy
		removedLines := 0
		if privacy.contentActive() {
			day.Messages, removedLines = privacy.filterMessages(day.Messages)
			if !dayHasVisibleText(day.Messages) {
				recordSkip(it, skipReasonPrivacyNoVisibleLines)
				rep.SkippedByPrivacy++
				oc.Status = "skipped"
				oc.Reason = skipReasonPrivacyNoVisibleLines
				preOutcomes = append(preOutcomes, oc)
				continue
			}
		}

		var existingRec ExtractDoneRecord
		hadDone := false
		if rec, has, lerr := done.Latest(it.Chat, it.Day, it.Fingerprint); lerr != nil {
			addError("done lookup %s: %v", key, lerr)
		} else if has {
			existingRec, hadDone = rec, true
		}

		if privacy.contentActive() && hadDone {
			chatPrivate, _ := privacy.privateChatIdentity(it.Chat)
			if existingRec.PrivacyGuard != guardID && (removedLines > 0 || chatPrivate) {
				recordSkip(it, skipReasonUnsafeArchivedAnswer)
				rep.SkippedUnsafeArchive++
				oc.Status = "skipped"
				oc.Reason = skipReasonUnsafeArchivedAnswer
				preOutcomes = append(preOutcomes, oc)
				continue
			}
		}

		if hadDone {
			replayGroupKey := existingRec.Month + "\x00" + existingRec.ArchiveKey
			if existingJob, ok := replayByKey[replayGroupKey]; ok {
				existingJob.items = append(existingJob.items, r)
				existingJob.doneRecs[key] = existingRec
				existingJob.dayByDate[it.Day] = day
				continue
			}
			parts, answerBytes, aerr := loadArchivedParts(deps.Store, existingRec, validator)
			if aerr == nil && len(parts) > 0 {
				batchDays := append([]string(nil), existingRec.BatchDays...)
				if len(batchDays) == 0 {
					batchDays = []string{it.Day}
				}
				job := &replayBatchJob{
					chat:          it.Chat,
					month:         existingRec.Month,
					archiveKey:    existingRec.ArchiveKey,
					batchDays:     batchDays,
					parts:         parts,
					items:         []RankedQueueItem{r},
					doneRecs:      map[string]ExtractDoneRecord{key: existingRec},
					dayByDate:     map[string]KBDay{it.Day: day},
					privacy:       privacy,
					answerBytes:   answerBytes,
					skippedRanges: append([]SkippedLineRange(nil), existingRec.SkippedRanges...),
				}
				replayByKey[replayGroupKey] = job
				replayOrder = append(replayOrder, job)
				continue
			} else if aerr != nil {
				addError("archive replay %s: %v", key, aerr)
			}
		}

		// Fresh day: queue for same-chat multi-day packing (1 day is a 1-day batch).
		freshDays = append(freshDays, PackedDay{
			Ranked:  r,
			Day:     day,
			Privacy: privacy,
			Tokens:  EstimateDayBodyTokens(day),
		})
	}

	rawPackedBatches := PackChatDays(freshDays, cfg.PackTargetBodyTokens, cfg.PackMaxSpanDays)
	packedBatches := make([]PackedBatch, 0, len(rawPackedBatches))
	for _, b := range rawPackedBatches {
		if !cfg.Admission.Disabled {
			kind := chatNames.kind(ctx, b.Chat)
			kbDays := make([]KBDay, len(b.Days))
			for i, d := range b.Days {
				kbDays[i] = d.Day
			}
			if admit, reason := AdmitBatchStructural(kind, kbDays, cfg.Admission); !admit {
				for _, d := range b.Days {
					it := d.Ranked.Item
					key := QueueKey(it.Chat, it.Day, it.Fingerprint)
					if serr := queue.Skip(it, reason); serr != nil {
						addError("skip structurally excluded batch item %s: %v", key, serr)
					}
					rep.SkippedStructural++
					preOutcomes = append(preOutcomes, UnitOutcome{
						Chat: it.Chat, Day: it.Day, Fingerprint: it.Fingerprint,
						Key: key, Tier: int(d.Ranked.Tier),
						Status: "skipped", Reason: reason,
					})
				}
				continue
			}
		}
		packedBatches = append(packedBatches, b)
	}
	rep.BatchesPacked = len(packedBatches)

	jobsList := make([]execJob, 0, len(replayOrder)+len(packedBatches))
	for _, rj := range replayOrder {
		jobsList = append(jobsList, execJob{replay: rj})
	}
	for i := range packedBatches {
		b := packedBatches[i]
		jobsList = append(jobsList, execJob{fresh: &b})
	}

	gate := NewModelGate(cfg.MaxConcurrency, cfg.MaxRPM, cfg.Now, cfg.Sleep)
	var modelCalls atomic.Int64
	var archived atomic.Int64
	var doneMarked atomic.Int64
	var refusalSkips atomic.Int64
	var unreadableSkips atomic.Int64
	var bisectRetries atomic.Int64
	var memPeak atomic.Int64
	var memYields atomic.Int64
	memPeak.Store(rep.MemoryPeakMiB)

	var commitMu sync.Mutex
	var (
		pendingAcks           []QueueItem
		committedKeys         = map[string]bool{}
		ackedKeys             = map[string]bool{}
		lastCheckpointAttempt = cfg.Now()
		checkpointErr         error
		checkpointStop        atomic.Bool
		popIdx                *populationSlotIndex
		popIdxLoaded          bool
	)
	var ackPendingLocked func() error
	var flushCheckpointLocked func(force bool, reason string) error

	ackPendingLocked = func() error {
		for i, it := range pendingAcks {
			if err := queue.Ack(it); err != nil {
				pendingAcks = pendingAcks[i:]
				return fmt.Errorf("ack queue item: %w", err)
			}
			ackedKeys[QueueKey(it.Chat, it.Day, it.Fingerprint)] = true
		}
		pendingAcks = nil
		return nil
	}

	flushCheckpointLocked = func(force bool, reason string) error {
		pendingBytes := cfg.Sink.PendingHistoryBytes()
		needsPublish := cfg.Sink.NeedsHistoryPublish()
		if pendingBytes == 0 && !needsPublish {
			if err := ackPendingLocked(); err != nil {
				checkpointErr = err
				return err
			}
			checkpointErr = nil
			return nil
		}
		now := cfg.Now()
		if !historyCheckpointDue(now, lastCheckpointAttempt, pendingBytes, force) {
			return nil
		}
		lastCheckpointAttempt = now
		saved, err := cfg.Sink.FlushHistory()
		if saved {
			rep.CheckpointSaves++
		}
		if err != nil {
			rep.CheckpointFlushFailures++
			checkpointErr = err
			addError("history checkpoint (%s): %v", reason, err)
			if pendingBytes >= HistoryMaxPendingCommitBytes {
				checkpointStop.Store(true)
				ys.trigger(historyCheckpointStopReason)
				logf("history executor: checkpoint save failed at the pending-byte cap; stopping new units")
			}
			return err
		}
		if err := ackPendingLocked(); err != nil {
			checkpointErr = err
			addError("history checkpoint acknowledgement (%s): %v", reason, err)
			return err
		}
		checkpointErr = nil
		return nil
	}

	checkYield := func(items []RankedQueueItem) ([]UnitOutcome, bool) {
		makeAll := func(status, reason string) []UnitOutcome {
			out := make([]UnitOutcome, len(items))
			for i, r := range items {
				it := r.Item
				out[i] = UnitOutcome{
					Chat: it.Chat, Day: it.Day, Fingerprint: it.Fingerprint,
					Key: QueueKey(it.Chat, it.Day, it.Fingerprint), Tier: int(r.Tier),
					Status: status, Reason: reason,
				}
			}
			return out
		}
		if cfg.Mode != ModeShadow && checkpointStop.Load() {
			return makeAll("yielded", historyCheckpointStopReason), true
		}
		if yield, miB := guard.ShouldYield(); yield {
			ys.trigger("memory_pressure")
			recordMemPeak(&memPeak, miB)
			memYields.Add(1)
			return makeAll("yielded", "memory_pressure"), true
		}
		recordMemPeak(&memPeak, guard.Sample())
		if cfg.YieldCheck != nil {
			if y, reason := cfg.YieldCheck(ctx); y {
				ys.trigger(reason)
				return makeAll("yielded", reason), true
			}
		}
		if ctx.Err() != nil {
			return makeAll("skipped", ctx.Err().Error()), true
		}
		return nil, false
	}

	makeErrorOutcomes := func(items []RankedQueueItem, errMsg string) []UnitOutcome {
		out := make([]UnitOutcome, len(items))
		for i, r := range items {
			it := r.Item
			out[i] = UnitOutcome{
				Chat: it.Chat, Day: it.Day, Fingerprint: it.Fingerprint,
				Key: QueueKey(it.Chat, it.Day, it.Fingerprint), Tier: int(r.Tier),
				Status: "error", Outcome: OutcomeFailed, Error: errMsg,
			}
		}
		return out
	}

	settleAndCommitLocked := func(
		items []RankedQueueItem,
		p *UnitProjection,
		replayed bool,
		batchModelCalls int,
		archiveMonth string,
		baseArchiveKey string,
		batchDays []string,
		partKeys []string,
		donePrompt string,
		doneRecs map[string]ExtractDoneRecord,
		skippedRanges []SkippedLineRange,
		nowRFCUnit string,
	) []UnitOutcome {
		if cfg.Population != nil && !popIdxLoaded {
			pop, perr := cfg.Population.SlotPopulation(ctx)
			if perr != nil {
				addError("slot population: %v", perr)
			} else {
				popIdx = indexPopulationBySlot(pop)
				popIdxLoaded = true
			}
		}
		asOf := cfg.Now().Format("2006-01-02")
		settleUnitProjectionWithIndex(p, popIdx, cfg.Corrections, asOf, cfg.Aliases)

		cur, hist := 0, 0
		for _, sr := range p.SlotResults {
			cur += len(sr.Decision.Current)
			hist += len(sr.Decision.Historical)
		}

		// Commit to store BEFORE appending ExtractDoneRecord so a sink failure
		// never marks an uncommitted unit as done. Because Curator.Observe is
		// idempotent on EntryID and evidence coordinates, a crash between commit
		// and done-marker write replays safely on the next round.
		if cfg.Mode != ModeShadow {
			if cfg.Sink == nil {
				return makeErrorOutcomes(items, "history executor: sink not configured for "+string(cfg.Mode)+" mode")
			}
			if cerr := cfg.Sink.CommitHistoryUnit(ctx, p, cfg.Mode); cerr != nil {
				return makeErrorOutcomes(items, "commit unit: "+cerr.Error())
			}
			if popIdxLoaded {
				popIdx.appendEntries(p.Entries)
			}
		}

		outcomeState := OutcomeComplete
		if len(skippedRanges) > 0 {
			outcomeState = OutcomePartial
		}

		// Write one per-day ExtractDoneRecord for each day in the batch so single-day
		// invalidation and status previews keep exact (chat, day, fingerprint) identity.
		for i, r := range items {
			it := r.Item
			key := QueueKey(it.Chat, it.Day, it.Fingerprint)
			existingRec, hadDone := doneRecs[key]
			appendMarker := !replayed || (hadDone && existingRec.Mode != string(cfg.Mode))
			if !appendMarker {
				continue
			}
			markerPrompt := donePrompt
			if replayed && existingRec.Prompt != "" {
				markerPrompt = existingRec.Prompt
			}
			guardForMarker := guardID
			if replayed {
				guardForMarker = existingRec.PrivacyGuard
			}
			mc := 0
			if i == 0 && !replayed {
				mc = batchModelCalls
			}
			var bd []string
			if len(batchDays) > 1 {
				bd = batchDays
			}
			var pk []string
			if len(partKeys) > 1 || (len(partKeys) == 1 && partKeys[0] != baseArchiveKey) {
				pk = partKeys
			}
			inputVersion := HistoryInputVersion
			if replayed {
				inputVersion = existingRec.InputVersion
			}
			doneRec := ExtractDoneRecord{
				Key: key, Chat: it.Chat, Day: it.Day, Fingerprint: it.Fingerprint,
				Batch: it.Batch, Mode: string(cfg.Mode), Prompt: markerPrompt, At: nowRFCUnit,
				Month: archiveMonth, ArchiveKey: baseArchiveKey, AnswerBytes: p.AnswerBytes,
				Observations: p.Observations, Facts: p.Facts, NonRealFiltered: p.NonRealFiltered,
				Entries: len(p.Entries), Slots: len(p.SlotResults),
				ModelCalls: mc, Replayed: replayed,
				PrivacyGuard:  guardForMarker,
				BatchDays:     bd,
				Parts:         pk,
				InputVersion:  inputVersion,
				Outcome:       outcomeState,
				SkippedRanges: skippedRanges,
			}
			if derr := done.Append(doneRec); derr != nil {
				return makeErrorOutcomes(items, "write done marker: "+derr.Error())
			}
			doneMarked.Add(1)
		}

		buildOutcomes := func(status string) []UnitOutcome {
			out := make([]UnitOutcome, len(items))
			for i, r := range items {
				it := r.Item
				oc := UnitOutcome{
					Chat: it.Chat, Day: it.Day, Fingerprint: it.Fingerprint,
					Key: QueueKey(it.Chat, it.Day, it.Fingerprint), Tier: int(r.Tier),
					Status: status, Outcome: outcomeState,
					SkippedRanges: skippedRanges, Replayed: replayed,
				}
				if i == 0 {
					oc.Entries = len(p.Entries)
					oc.Facts = p.Facts
					oc.Slots = len(p.SlotResults)
					oc.Current = cur
					oc.Historical = hist
					if !replayed {
						oc.ModelCalls = batchModelCalls
					}
				}
				out[i] = oc
			}
			return out
		}

		if cfg.Mode == ModeShadow {
			return buildOutcomes("shadow")
		}
		for _, r := range items {
			it := r.Item
			committedKeys[QueueKey(it.Chat, it.Day, it.Fingerprint)] = true
			committedUnits.Add(1)
			pendingAcks = append(pendingAcks, it)
		}
		if ferr := flushCheckpointLocked(false, "periodic batch"); ferr != nil {
			checkpointErr = ferr
		}
		if outcomeState == OutcomePartial {
			return buildOutcomes("partial")
		}
		if replayed {
			return buildOutcomes("replayed")
		}
		return buildOutcomes("processed")
	}

	processReplayJob := func(rj *replayBatchJob) []UnitOutcome {
		if yOut, stopped := checkYield(rj.items); stopped {
			return yOut
		}
		if cfg.Processor == nil {
			return makeErrorOutcomes(rj.items, ErrProcessorMissing.Error())
		}
		nowRFCUnit := cfg.Now().UTC().Format(time.RFC3339Nano)
		// Load any companion days of a multi-day archive not already in rj.dayByDate
		// so verify.Window sees the exact composite line numbers used during extraction.
		dayInputs := make([]BatchDayInput, 0, len(rj.batchDays))
		queuedDays := make(map[string]bool, len(rj.items))
		itemByDay := make(map[string]QueueItem, len(rj.items))
		for _, r := range rj.items {
			queuedDays[r.Item.Day] = true
			itemByDay[r.Item.Day] = r.Item
		}
		for _, d := range rj.batchDays {
			item, ok := itemByDay[d]
			if !ok {
				item = QueueItem{Chat: rj.chat, Day: d}
			}
			kbDay, loaded := rj.dayByDate[d]
			if !loaded {
				var derr error
				kbDay, derr = deps.KB.ReadDay(ctx, rj.chat, d)
				if derr != nil {
					if errors.Is(derr, ErrDayNotFound) {
						kbDay = KBDay{Day: d}
					} else {
						return makeErrorOutcomes(rj.items, derr.Error())
					}
				} else if rj.privacy.contentActive() {
					kbDay.Messages, _ = rj.privacy.filterMessages(kbDay.Messages)
				}
			}
			dayInputs = append(dayInputs, BatchDayInput{Item: item, Day: kbDay})
		}

		res, err := cfg.Processor.ReplayBatch(ctx, BatchReplayRequest{
			Chat:     rj.chat,
			Days:     dayInputs,
			Parts:    rj.parts,
			Language: cfg.Language,
			NowRFC:   nowRFCUnit,
			Privacy:  rj.privacy,
		})
		if err != nil {
			return makeErrorOutcomes(rj.items, "replay answer: "+err.Error())
		}

		entries := res.Entries
		if len(rj.items) < len(rj.batchDays) {
			// When replaying a subset of a multi-day archive (e.g. pilot scoped to one
			// month), keep only entries with evidence touching the queued day(s).
			entries = filterEntriesForDays(entries, queuedDays)
		}

		var batchDaysOut []string
		if len(rj.batchDays) > 1 {
			batchDaysOut = rj.batchDays
		}
		var firstText string
		var donePrompt string
		if len(rj.parts) > 0 {
			firstText = rj.parts[0].Text
			donePrompt = rj.parts[0].Prompt
		}
		p := &UnitProjection{
			Item:            rj.items[0].Item,
			BatchDays:       batchDaysOut,
			AsOf:            cfg.Now().Format("2006-01-02"),
			RawAnswer:       firstText,
			AnswerBytes:     rj.answerBytes,
			Observations:    res.Observations,
			Facts:           res.Facts,
			NonRealFiltered: res.NonRealFiltered,
			Entries:         entries,
		}
		var partKeys []string
		for _, rec := range rj.doneRecs {
			if len(rec.Parts) > 0 {
				partKeys = rec.Parts
				break
			}
		}

		commitMu.Lock()
		defer commitMu.Unlock()
		return settleAndCommitLocked(
			rj.items, p, true, 0,
			rj.month, rj.archiveKey, rj.batchDays, partKeys,
			donePrompt, rj.doneRecs, rj.skippedRanges, nowRFCUnit,
		)
	}

	var runFreshBatch func(chat string, subDays []PackedDay) []UnitOutcome
	runFreshBatch = func(chat string, subDays []PackedDay) []UnitOutcome {
		items := make([]RankedQueueItem, len(subDays))
		for i, d := range subDays {
			items[i] = d.Ranked
		}
		if yOut, stopped := checkYield(items); stopped {
			return yOut
		}
		if cfg.Processor == nil {
			return makeErrorOutcomes(items, ErrProcessorMissing.Error())
		}
		if cfg.Model == nil {
			return makeErrorOutcomes(items, "history executor: model caller not configured")
		}

		nowRFCUnit := cfg.Now().UTC().Format(time.RFC3339Nano)
		privacy := subDays[0].Privacy
		if len(cfg.PrivacyKeywords) > 0 {
			privacy.DisplayName = chatNames.name(ctx, chat)
		}
		dayInputs := make([]BatchDayInput, len(subDays))
		for i, d := range subDays {
			dayInputs[i] = BatchDayInput{Item: d.Ranked.Item, Day: d.Day}
		}

		batchCalls := 0
		res, err := cfg.Processor.ExtractBatch(ctx, BatchExtractRequest{
			Chat:              chat,
			Days:              dayInputs,
			Language:          cfg.Language,
			NowRFC:            nowRFCUnit,
			Multiple:          len(ranked) >= 2,
			Privacy:           privacy,
			MaxLineSplitDepth: cfg.MaxLineSplitDepth,
			Call: func(callCtx context.Context, creq ContractRequest) (string, error) {
				release, gerr := gate.Acquire(callCtx)
				if gerr != nil {
					return "", gerr
				}
				ans, merr := cfg.Model.CallContract(callCtx, creq)
				release()
				modelCalls.Add(1)
				batchCalls++
				return ans, merr
			},
		})
		if err != nil {
			// Bounded date-bisect retry for multi-day batches ONLY on content-
			// isolatable errors (refusal, unreadable output, or context/input too
			// long). Transient failures (rate limit/429, 5xx, network, timeout,
			// ErrUnavailable) stop the batch immediately without bisecting and
			// leave all days pending for a later round.
			if len(subDays) > 1 {
				if ctx.Err() == nil && isContentIsolatableError(err) {
					bisectRetries.Add(1)
					mid := len(subDays) / 2
					left := runFreshBatch(chat, subDays[:mid])
					right := runFreshBatch(chat, subDays[mid:])
					return append(left, right...)
				}
				return makeErrorOutcomes(items, err.Error())
			}
			// Single-day terminal handling: refusal or exhausted unreadable skips
			// cleanly without infinite retries.
			it := subDays[0].Ranked.Item
			oc := UnitOutcome{
				Chat: it.Chat, Day: it.Day, Fingerprint: it.Fingerprint,
				Key: QueueKey(it.Chat, it.Day, it.Fingerprint), Tier: int(subDays[0].Ranked.Tier),
				ModelCalls: batchCalls,
			}
			if errors.Is(err, model.ErrRefused) {
				oc.Status = "skipped"
				oc.Reason = skipReasonModelRefused
				refusalSkips.Add(1)
				if werr := refusalSkipStore.Append(RefusalSkipRecord{
					Key: oc.Key, Reason: skipReasonModelRefused, At: nowRFCUnit,
				}); werr != nil {
					addError("write refusal skip marker %s: %v", oc.Key, werr)
				}
				commitMu.Lock()
				if aerr := queue.Ack(it); aerr != nil {
					addError("ack refused queue item %s: %v", oc.Key, aerr)
				} else {
					ackedKeys[oc.Key] = true
				}
				commitMu.Unlock()
				return []UnitOutcome{oc}
			}
			if errors.Is(err, model.ErrUnreadableOutput) {
				oc.Status = "skipped"
				oc.Reason = SkipReasonUnreadableExhausted
				unreadableSkips.Add(1)
				commitMu.Lock()
				if serr := queue.Skip(it, SkipReasonUnreadableExhausted); serr != nil {
					addError("skip unreadable queue item %s: %v", oc.Key, serr)
				}
				commitMu.Unlock()
				return []UnitOutcome{oc}
			}
			oc.Status = "error"
			oc.Outcome = OutcomeFailed
			oc.Error = err.Error()
			return []UnitOutcome{oc}
		}

		if res.Refused && len(subDays) == 1 {
			it := subDays[0].Ranked.Item
			oc := UnitOutcome{
				Chat: it.Chat, Day: it.Day, Fingerprint: it.Fingerprint,
				Key: QueueKey(it.Chat, it.Day, it.Fingerprint), Tier: int(subDays[0].Ranked.Tier),
				Status: "skipped", Reason: skipReasonModelRefused, ModelCalls: batchCalls,
			}
			refusalSkips.Add(1)
			if werr := refusalSkipStore.Append(RefusalSkipRecord{
				Key: oc.Key, Reason: skipReasonModelRefused, At: nowRFCUnit,
			}); werr != nil {
				addError("write refusal skip marker %s: %v", oc.Key, werr)
			}
			commitMu.Lock()
			if aerr := queue.Ack(it); aerr != nil {
				addError("ack refused queue item %s: %v", oc.Key, aerr)
			} else {
				ackedKeys[oc.Key] = true
			}
			commitMu.Unlock()
			return []UnitOutcome{oc}
		}
		if res.UnreadableExhausted && len(subDays) == 1 {
			it := subDays[0].Ranked.Item
			oc := UnitOutcome{
				Chat: it.Chat, Day: it.Day, Fingerprint: it.Fingerprint,
				Key: QueueKey(it.Chat, it.Day, it.Fingerprint), Tier: int(subDays[0].Ranked.Tier),
				Status: "skipped", Reason: SkipReasonUnreadableExhausted, ModelCalls: batchCalls,
			}
			unreadableSkips.Add(1)
			commitMu.Lock()
			if serr := queue.Skip(it, SkipReasonUnreadableExhausted); serr != nil {
				addError("skip unreadable queue item %s: %v", oc.Key, serr)
			}
			commitMu.Unlock()
			return []UnitOutcome{oc}
		}

		// Archive raw answer(s) before committing or writing done markers.
		arch, aerr := deps.Store.RawArchive()
		if aerr != nil {
			return makeErrorOutcomes(items, "open raw archive: "+aerr.Error())
		}
		batchDays := make([]string, len(subDays))
		batchItems := make([]QueueItem, len(subDays))
		for i, d := range subDays {
			batchDays[i] = d.Ranked.Item.Day
			batchItems[i] = d.Ranked.Item
		}
		headItem := subDays[0].Ranked.Item
		archiveMonth := headItem.Day
		if len(archiveMonth) >= 7 {
			archiveMonth = archiveMonth[:7]
		}
		baseArchiveKey := ArchiveKeyFor(headItem.Chat, headItem.Day, headItem.Fingerprint)
		var batchDaysMeta []string
		if len(subDays) > 1 {
			baseArchiveKey = ArchiveKeyForBatch(chat, batchDays, BatchFingerprint(batchItems))
			batchDaysMeta = batchDays
		}

		answerBytes := 0
		partKeys := make([]string, 0, len(res.Parts))
		donePrompt := schema.DailyPrompt
		var firstRaw string
		for i, pt := range res.Parts {
			if i == 0 {
				firstRaw = pt.Text
				if pt.Prompt != "" {
					donePrompt = pt.Prompt
				}
			}
			partKey := baseArchiveKey
			if len(res.Parts) > 1 || pt.Part != "" {
				partKey = ArchivePartKey(baseArchiveKey, pt.Part)
			}
			prov := pt.Provenance
			if prov == nil {
				prov = archiveProvenance(ctx, deps, headItem, subDays[0].Day)
			}
			prompt := pt.Prompt
			if prompt == "" {
				prompt = schema.DailyPrompt
			}
			if aerr := arch.Append(archiveMonth, RawEntry{
				Key:          partKey,
				Chat:         chat,
				Day:          headItem.Day,
				BatchDays:    batchDaysMeta,
				Part:         pt.Part,
				InputVersion: HistoryInputVersion,
				At:           nowRFCUnit,
				Step:         "daily",
				Prompt:       prompt,
				Text:         pt.Text,
				Provenance:   prov,
			}); aerr != nil {
				return makeErrorOutcomes(items, "archive raw answer: "+aerr.Error())
			}
			archived.Add(1)
			answerBytes += len(pt.Text)
			partKeys = append(partKeys, partKey)
		}

		p := &UnitProjection{
			Item:            headItem,
			BatchDays:       batchDaysMeta,
			AsOf:            cfg.Now().Format("2006-01-02"),
			RawAnswer:       firstRaw,
			AnswerBytes:     answerBytes,
			Observations:    res.Observations,
			Facts:           res.Facts,
			NonRealFiltered: res.NonRealFiltered,
			Entries:         res.Entries,
		}

		commitMu.Lock()
		defer commitMu.Unlock()
		return settleAndCommitLocked(
			items, p, false, batchCalls,
			archiveMonth, baseArchiveKey, batchDays, partKeys,
			donePrompt, nil, res.SkippedRanges, nowRFCUnit,
		)
	}

	// Worker pool bounded by MaxConcurrency.
	workers := cfg.MaxConcurrency
	if workers > len(jobsList) {
		workers = len(jobsList)
	}
	outcomes := make([]UnitOutcome, 0, len(ranked))
	outcomes = append(outcomes, preOutcomes...)

	if workers > 0 {
		jobsCh := make(chan execJob)
		var wg sync.WaitGroup
		var outMu sync.Mutex
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for job := range jobsCh {
					var res []UnitOutcome
					switch {
					case job.replay != nil:
						res = processReplayJob(job.replay)
					case job.fresh != nil:
						res = runFreshBatch(job.fresh.Chat, job.fresh.Days)
					}
					outMu.Lock()
					outcomes = append(outcomes, res...)
					outMu.Unlock()
				}
			}()
		}
	dispatch:
		for _, job := range jobsList {
			if ys.stopped() || checkpointStop.Load() {
				break
			}
			select {
			case jobsCh <- job:
			case <-ctx.Done():
				break dispatch
			}
		}
		close(jobsCh)
		wg.Wait()
	}

	// Round-end / cancellation / exit checkpoint.
	commitMu.Lock()
	if len(pendingAcks) > 0 {
		_ = flushCheckpointLocked(true, "round end")
	}
	for i := range outcomes {
		oc := &outcomes[i]
		oc.Acked = ackedKeys[oc.Key]
		if committedKeys[oc.Key] && !oc.Acked && oc.Status != "error" && oc.Status != "yielded" {
			oc.Status = "error"
			oc.Outcome = OutcomeFailed
			if checkpointErr != nil {
				oc.Error = "checkpoint not durable: " + checkpointErr.Error()
			} else {
				oc.Error = "queue acknowledgement not completed"
			}
		}
	}
	commitMu.Unlock()

	rep.Outcomes = outcomes
	for _, oc := range outcomes {
		switch oc.Status {
		case "processed":
			rep.Processed++
		case "partial":
			rep.Partial++
		case "replayed":
			rep.Replayed++
			rep.Processed++
		case "shadow":
			rep.Shadow++
			if oc.Outcome == OutcomePartial {
				rep.Partial++
			}
		case "yielded":
			if rep.YieldReason == "" {
				rep.YieldReason = oc.Reason
			}
			rep.Yielded = true
		case "error":
			addError("unit %s/%s: %s", oc.Chat, oc.Day, oc.Error)
		}
		if oc.Acked {
			rep.Acked++
		}
		rep.EntriesProduced += oc.Entries
		rep.FactsProduced += oc.Facts
		rep.SlotResults += oc.Slots
		rep.CurrentValues += oc.Current
		rep.HistoricalValues += oc.Historical
	}
	rep.ModelCalls = int(modelCalls.Load())
	rep.Committed = int(committedUnits.Load())
	rep.Archived = int(archived.Load())
	rep.DoneMarked = int(doneMarked.Load())
	rep.SkippedByRefusal += int(refusalSkips.Load())
	rep.SkippedUnreadable += int(unreadableSkips.Load())
	rep.BisectRetries = int(bisectRetries.Load())
	rep.MemoryPeakMiB = memPeak.Load()
	rep.MemoryYields = int(memYields.Load())
	if ys.stopped() && rep.YieldReason == "" {
		rep.YieldReason = ys.reasonOr("yield_signal")
		rep.Yielded = true
	}
	if ctx.Err() != nil {
		return finish(), ctx.Err()
	}
	return finish(), nil
}

func filterEntriesForDays(entries []*entry.Entry, days map[string]bool) []*entry.Entry {
	if len(entries) == 0 || len(days) == 0 {
		return entries
	}
	out := make([]*entry.Entry, 0, len(entries))
	for _, e := range entries {
		if e == nil {
			continue
		}
		if len(e.Evidence) == 0 {
			out = append(out, e)
			continue
		}
		matched := false
		for _, ev := range e.Evidence {
			if ev.Day == "" || days[ev.Day] {
				matched = true
				break
			}
		}
		if matched {
			out = append(out, e)
		}
	}
	return out
}

func loadArchivedParts(store *Store, rec ExtractDoneRecord, validate func(string) error) ([]BatchPartOutput, int, error) {
	keys := rec.Parts
	if len(keys) == 0 {
		keys = []string{rec.ArchiveKey}
	}
	arch, err := store.RawArchive()
	if err != nil {
		return nil, 0, err
	}
	wanted := make(map[string]bool, len(keys))
	for _, k := range keys {
		wanted[k] = true
	}
	byKey := make(map[string][]RawEntry, len(keys))
	err = arch.StreamMonth(rec.Month, func(e RawEntry) error {
		if wanted[e.Key] {
			byKey[e.Key] = append(byKey[e.Key], e)
		}
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	parts := make([]BatchPartOutput, 0, len(keys))
	totalBytes := 0
	for _, k := range keys {
		matched := byKey[k]
		if len(matched) == 0 {
			return nil, 0, fmt.Errorf("archived answer key %q not found in %s", k, rec.Month)
		}
		chosen, serr := selectLastValidRawEntry(matched, validate)
		if serr != nil {
			return nil, 0, serr
		}
		prompt := chosen.Prompt
		if prompt == "" {
			prompt = rec.Prompt
		}
		parts = append(parts, BatchPartOutput{
			Part:       chosen.Part,
			Prompt:     prompt,
			Text:       chosen.Text,
			Provenance: chosen.Provenance,
		})
		totalBytes += len(chosen.Text)
	}
	return parts, totalBytes, nil
}

func archiveProvenance(ctx context.Context, deps ExecDeps, it QueueItem, day KBDay) *schema.Provenance {
	entityKind, id, normRef := provenance.SplitRef(it.Chat)
	var m kbsrc.Meta
	if entityKind != "" && id != "" {
		if ad, ok := deps.KB.(*KBSourceAdapter); ok && ad != nil && ad.Src != nil {
			if detail, err := ad.Src.Get(ctx, entityKind, id); err == nil {
				m = kbsrc.DecodeMeta(detail)
			}
		}
	}
	s1Lines := provenance.S1LinesUnknown
	if strings.HasPrefix(normRef, "chats/persona-") && len(day.Messages) > 0 {
		bodies := make([]string, len(day.Messages))
		for i, msg := range day.Messages {
			bodies[i] = norm.Parse(msg.N, msg.Text).Body
		}
		s1Lines = provenance.CheckS1Lines(bodies)
	}
	return provenance.Derive(provenance.Input{
		Ref:       normRef,
		Kind:      m.Kind,
		Name:      m.Name,
		Space:     m.Space,
		Workspace: provenance.TagValue(m.Tags, "workspace:"),
		Tags:      m.Tags,
		S1Lines:   s1Lines,
	})
}

func recordMemPeak(peak *atomic.Int64, miB int64) {
	for {
		cur := peak.Load()
		if miB <= cur || peak.CompareAndSwap(cur, miB) {
			return
		}
	}
}

// SortOutcomes orders outcomes deterministically by Key.
func SortOutcomes(out []UnitOutcome) {
	sort.SliceStable(out, func(i, j int) bool { return out[i].Key < out[j].Key })
}
