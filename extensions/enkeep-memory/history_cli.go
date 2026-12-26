package main

// Controlled History Lane operations for initial shadow / pilot acceptance and
// one-click rollback for the history lane. Every command prints structured JSON to stdout
// and never prints rule bodies, chat text or any raw answer: status reports only
// counts and the non-sensitive configuration summary; purge reports deterministic
// entry/evidence counts and the preserved artifacts; replay reports settlement
// counts for one month with zero model calls.
//
// Operational safety: history-purge rewrites state.json, so like migrate/clean-sources
// it is intended to run with the extension stopped (the hub restarts the program after
// the operator's rollback). history-status and history-replay are read-only.

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/curate"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/history"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/kbsrc"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/store"
)

var historyCLIMonthRe = regexp.MustCompile(`^[0-9]{4}-(0[1-9]|1[0-2])$`)

// printHistoryJSON emits the structured command report with stable indentation.
func printHistoryJSON(v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(b))
	return nil
}

// loadHistoryCLIConfig resolves the effective lane config for a CLI run. Without
// -config it reports the shipped defaults (the CLI process has no hub settings);
// with -config it parses either a full extension config document or a partial
// {"history_lane": {...}} overlay through the same ParseConfig validation and
// normalization the daemon uses.
func loadHistoryCLIConfig(configPath string) (curate.HistoryLaneConfig, string, error) {
	p := strings.TrimSpace(configPath)
	if p == "" {
		return curate.DefaultHistoryLane(), "shipped_defaults", nil
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return curate.HistoryLaneConfig{}, "", fmt.Errorf("read config %s: %w", p, err)
	}
	cfg, err := curate.ParseConfig(raw)
	if err != nil {
		return curate.HistoryLaneConfig{}, "", fmt.Errorf("parse config: %w", err)
	}
	return cfg.HistoryLane, "config_file", nil
}

// historyConfigSummary is the privacy-safe configuration projection for
// history-status: routing flags and numeric limits only (no windows content beyond
// the configured ranges, no source identifiers beyond the configured list).
type historyConfigSummary struct {
	ConfigSource            string   `json:"config_source"`
	Enabled                 bool     `json:"enabled"`
	Mode                    string   `json:"mode"`
	ShadowLegacy            bool     `json:"shadow_legacy"`
	ModelSet                bool     `json:"model_set"`
	Model                   string   `json:"model,omitempty"`
	Effort                  string   `json:"effort"`
	MaxTokens               int      `json:"max_tokens"`
	MaxConcurrency          int      `json:"max_concurrency"`
	MaxRPM                  int      `json:"max_rpm"`
	MemoryYieldMiB          int      `json:"memory_yield_mib"`
	EffectiveMemoryYieldMiB int      `json:"effective_memory_yield_mib"`
	MaxCallsPerNight        int      `json:"max_calls_per_night"`
	MaxBytesPerNight        int      `json:"max_bytes_per_night"`
	MaxDaysPerNight         int      `json:"max_days_per_night"`
	Windows                 []string `json:"windows"`
	Sources                 []string `json:"sources"`
	HistoryHorizon          string   `json:"history_horizon,omitempty"`
	PilotMonths             []string `json:"pilot_months"`
	PilotChatsCount         int      `json:"pilot_chats_count"`
}

func newHistoryConfigSummary(hl curate.HistoryLaneConfig, source string) historyConfigSummary {
	return historyConfigSummary{
		ConfigSource:            source,
		Enabled:                 hl.Enabled,
		Mode:                    curate.NormalizeHistoryMode(hl.Mode),
		ShadowLegacy:            hl.Shadow,
		ModelSet:                strings.TrimSpace(hl.Model) != "",
		Model:                   strings.TrimSpace(hl.Model),
		Effort:                  hl.Effort,
		MaxTokens:               hl.MaxTokens,
		MaxConcurrency:          hl.MaxConcurrency,
		MaxRPM:                  hl.MaxRPM,
		MemoryYieldMiB:          hl.MemoryYieldMiB,
		EffectiveMemoryYieldMiB: int(hl.EffectiveMemoryYieldMiB()),
		MaxCallsPerNight:        hl.MaxCallsPerNight,
		MaxBytesPerNight:        hl.MaxBytesPerNight,
		MaxDaysPerNight:         hl.MaxDaysPerNight,
		Windows:                 hl.Windows,
		Sources:                 hl.Sources,
		HistoryHorizon:          hl.HistoryHorizon,
		PilotMonths:             hl.PilotMonths,
		PilotChatsCount:         len(hl.PilotChats),
	}
}

// historyScopePreview is the read-only pending-work preflight under the
// current source allow-list and (in pilot mode) month/chat scope. All values
// are counts; no chat ids or source names are added beyond the existing
// configured-source summary.
type historyScopePreview struct {
	PendingHistoryTotal        int `json:"pending_history_total"`
	ExcludedBySource           int `json:"excluded_by_source"`
	PendingInScope             int `json:"pending_in_scope"`
	AlreadyExtractedReplayable int `json:"already_extracted_replayable"`
	NeedsModelCall             int `json:"needs_model_call"`
}

// historyStatusReport is the history-status JSON document.
type historyStatusReport struct {
	Command        string                    `json:"command"`
	GeneratedAt    string                    `json:"generated_at"`
	SidecarPresent bool                      `json:"sidecar_present"`
	Queue          history.QueueEventCounts  `json:"queue"`
	ExtractDone    int                       `json:"extract_done"`
	RawArchive     historyRawArchiveSummary  `json:"raw_archive"`
	Config         historyConfigSummary      `json:"config"`
	ScopePreview   *historyScopePreview      `json:"scope_preview,omitempty"`
	LastRound      *history.LastRoundSummary `json:"last_round,omitempty"`
	Notes          []string                  `json:"notes,omitempty"`
}

type historyRawArchiveSummary struct {
	Months         []string       `json:"months"`
	EntriesByMonth map[string]int `json:"entries_by_month"`
	TotalEntries   int            `json:"total_entries"`
}

// historyStatusCmd: enkeep-memory history-status -state <data dir> [-config <config.json>]
//
// Prints queue pending/acked/skipped event counts, extract-done markers, monthly
// raw-archive statistics and the effective lane configuration summary. Read-only;
// it never prints message or answer content.
func historyStatusCmd(args []string) error {
	fs := flag.NewFlagSet("history-status", flag.ContinueOnError)
	stateDir := fs.String("state", "", "extension data directory containing state.json and the history/ sidecar")
	configPath := fs.String("config", "", "optional extension config JSON (full config or {\"history_lane\":{...}}); default: shipped defaults")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*stateDir) == "" {
		return fmt.Errorf("-state is required (the extension data directory)")
	}
	rep, err := runHistoryStatus(*stateDir, *configPath)
	if err != nil {
		return err
	}
	return printHistoryJSON(rep)
}

func runHistoryStatus(stateDir, configPath string) (*historyStatusReport, error) {
	dir := strings.TrimSpace(stateDir)
	hl, source, err := loadHistoryCLIConfig(configPath)
	if err != nil {
		return nil, err
	}
	rep := &historyStatusReport{
		Command:     "history-status",
		GeneratedAt: time.Now().UTC().Format(time.RFC3339Nano),
		Config:      newHistoryConfigSummary(hl, source),
		RawArchive:  historyRawArchiveSummary{Months: []string{}, EntriesByMonth: map[string]int{}},
	}
	histDir := filepath.Join(dir, history.DirName)
	if fi, statErr := os.Stat(histDir); statErr != nil || !fi.IsDir() {
		rep.Notes = append(rep.Notes, "history sidecar directory does not exist yet; the lane has never run in this data directory")
		return rep, nil
	}
	hs, err := history.Open(dir)
	if err != nil {
		return nil, fmt.Errorf("open history sidecar: %w", err)
	}
	rep.SidecarPresent = true
	// Older sidecars have no last-round file; an unreadable or malformed file
	// is likewise ignored rather than breaking the read-only status report.
	if lastRound, lerr := history.ReadLastRound(dir); lerr == nil {
		rep.LastRound = lastRound
	}
	queue := hs.TypedQueue()
	qCounts, err := queue.EventCounts()
	if err != nil {
		return nil, fmt.Errorf("queue counts: %w", err)
	}
	rep.Queue = qCounts
	doneStore := hs.ExtractDone()
	doneCount, err := doneStore.Count()
	if err != nil {
		return nil, fmt.Errorf("extract-done count: %w", err)
	}
	rep.ExtractDone = doneCount
	pending, err := queue.Pending()
	if err != nil {
		return nil, fmt.Errorf("pending queue: %w", err)
	}
	preview, perr := buildHistoryScopePreview(pending, hl, doneStore)
	if perr != nil {
		return nil, fmt.Errorf("scope preview: %w", perr)
	}
	rep.ScopePreview = preview
	arch, err := hs.RawArchive()
	if err != nil {
		return nil, fmt.Errorf("open raw archive: %w", err)
	}
	months, err := arch.Months()
	if err != nil {
		return nil, fmt.Errorf("archive months: %w", err)
	}
	rep.RawArchive.Months = months
	for _, m := range months {
		n, cerr := arch.CountMonth(m)
		if cerr != nil {
			return nil, fmt.Errorf("count archive month %s: %w", m, cerr)
		}
		rep.RawArchive.EntriesByMonth[m] = n
		rep.RawArchive.TotalEntries += n
	}
	return rep, nil
}

// buildHistoryScopePreview folds the pending queue through the exact source
// and pilot filters used by RunExecute, then counts done markers by the same
// QueueKey identity as the executor's replay lookup. It performs no writes,
// KB reads, archive reads or model calls.
func buildHistoryScopePreview(pending []history.QueueItem, hl curate.HistoryLaneConfig, done *history.ExtractDoneStore) (*historyScopePreview, error) {
	historyItems := make([]history.QueueItem, 0, len(pending))
	for _, it := range pending {
		if it.Era == history.EraHistory {
			historyItems = append(historyItems, it)
		}
	}
	cfg := history.ExecConfig{
		Mode:        history.NormalizeRunMode(hl.Mode),
		Sources:     hl.Sources,
		PilotMonths: hl.PilotMonths,
		PilotChats:  hl.PilotChats,
	}
	scoped, excluded := history.FilterExecutionScope(historyItems, cfg)
	preview := &historyScopePreview{
		PendingHistoryTotal: len(historyItems),
		ExcludedBySource:    excluded,
		PendingInScope:      len(scoped),
	}
	for _, it := range scoped {
		has, herr := done.Has(history.QueueKey(it.Chat, it.Day, it.Fingerprint))
		if herr != nil {
			return nil, herr
		}
		if has {
			preview.AlreadyExtractedReplayable++
		}
	}
	preview.NeedsModelCall = preview.PendingInScope - preview.AlreadyExtractedReplayable
	return preview, nil
}

// historyEraStoreAdapter adapts *store.Store to history.EraEntryStore for purge.
type historyEraStoreAdapter struct {
	st *store.Store
}

func (a historyEraStoreAdapter) Entries() map[string]*entry.Entry { return a.st.S.Entries }
func (a historyEraStoreAdapter) BeforePersist(pr history.PurgeReport) {
	a.st.MarkColdDirty(pr.PurgedIDs...)
	a.st.MarkColdDirty(pr.TrimmedMixedIDs...)
}
func (a historyEraStoreAdapter) Persist() error { return a.st.Save() }

// historyPurgeReport is the history-purge JSON document.
type historyPurgeReport struct {
	Command  string               `json:"command"`
	DryRun   bool                 `json:"dry_run"`
	StateDir string               `json:"state_dir"`
	Report   *history.PurgeReport `json:"report"`
	Note     string               `json:"note,omitempty"`
}

// historyPurgeCmd: enkeep-memory history-purge -state <data dir> [-dry-run]
//
// Removes the entries the history executor pilot/active lane wrote under era=history (every
// evidence row stamped history) via PurgeHistoryEra. The monthly raw archives and
// extract-done markers are preserved by design so a pilot month can be re-settled
// at zero model cost with history-replay. With -dry-run the same deterministic
// classification runs against the loaded state but nothing is saved. Run with the
// extension stopped so the daemon cannot rewrite state.json concurrently.
func historyPurgeCmd(args []string) error {
	fs := flag.NewFlagSet("history-purge", flag.ContinueOnError)
	stateDir := fs.String("state", "", "extension data directory containing state.json")
	dryRun := fs.Bool("dry-run", false, "classify and report without writing state.json")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*stateDir) == "" {
		return fmt.Errorf("-state is required (the extension data directory)")
	}
	rep, err := runHistoryPurge(*stateDir, *dryRun)
	if err != nil {
		return err
	}
	return printHistoryJSON(rep)
}

func runHistoryPurge(stateDir string, dryRun bool) (*historyPurgeReport, error) {
	dir := strings.TrimSpace(stateDir)
	st, err := store.Open(dir)
	if err != nil {
		return nil, fmt.Errorf("open state: %w", err)
	}
	if pending, _ := st.LiveDelta().PendingUpTo(); len(pending) > 0 {
		return nil, fmt.Errorf("refusing history-purge: %d pending event(s) in live-delta.jsonl; drain pending live-delta events before purging", len(pending))
	}
	if len(st.S.ClaimsReread) > 0 || len(st.S.ClaimsRereadBackups) > 0 {
		return nil, fmt.Errorf("refusing history-purge: authoritative claims re-read state is non-empty (claims_reread=%d, claims_reread_backups=%d); complete or resume the daily pass before purging", len(st.S.ClaimsReread), len(st.S.ClaimsRereadBackups))
	}
	rep := &historyPurgeReport{Command: "history-purge", DryRun: dryRun, StateDir: dir}
	if dryRun {
		pr := history.PurgeHistoryEraEntries(st.S.Entries)
		rep.Report = &pr
		rep.Note = "dry run: state.json was not modified; raw archives and done markers are always preserved"
		return rep, nil
	}
	hs, herr := history.Open(dir)
	if herr != nil {
		return nil, fmt.Errorf("open history sidecar: %w", herr)
	}
	pr, perr := history.PurgeHistoryEra(historyEraStoreAdapter{st: st}, hs)
	if perr != nil {
		return nil, fmt.Errorf("purge history era: %w", perr)
	}
	// Record claims patches for trimmed mixed entries so event replay matches
	// post-purge state.json: freshly frozen legacy entries emit cl_set, while
	// entries that already carried Claims emit cl_forget(era=history).
	if len(pr.TrimmedMixedIDs) > 0 {
		frozenSet := make(map[string]bool, len(pr.FrozenMixedIDs))
		for _, id := range pr.FrozenMixedIDs {
			frozenSet[id] = true
		}
		now := time.Now().UTC().Format(time.RFC3339)
		var evs []entry.Event
		for _, id := range pr.TrimmedMixedIDs {
			e := st.S.Entries[id]
			if e == nil {
				continue
			}
			p := &entry.EventPatch{
				KeepUpdated: true,
			}
			if frozenSet[id] && e.Claims != nil {
				p.ClSet = e.Claims.Clone()
			} else if e.Claims != nil {
				p.ClForget = []entry.ClaimForget{{Era: entry.EraHistory}}
			}
			if len(e.Evidence) == 0 {
				p.EvClear = true
			} else {
				p.EvSet = slices.Clone(e.Evidence)
			}
			evs = append(evs, entry.Event{
				V:      entry.EventVersionV2,
				At:     now,
				Run:    "history-purge",
				Kind:   entry.EvObserve,
				Entry:  id,
				Detail: "history era purge",
				Patch:  entry.MarshalPatch(p),
			})
		}
		if len(evs) > 0 {
			if aerr := st.AppendEvents(evs...); aerr != nil {
				return nil, fmt.Errorf("append history purge events: %w", aerr)
			}
		}
	}
	droppedIDs := make(map[string]bool, len(pr.PurgedIDs))
	for _, id := range pr.PurgedIDs {
		droppedIDs[id] = true
	}
	if serr := curate.ScrubPeriodicSidecarsForHistoryPurge(dir, droppedIDs); serr != nil {
		return nil, fmt.Errorf("scrub periodic sidecars: %w", serr)
	}
	rep.Report = pr
	rep.Note = "purged all-history pilot entries, trimmed mixed-era history evidence/claims, and scrubbed periodic sidecars; raw monthly archives and extract-done markers preserved; run with the extension stopped"
	return rep, nil
}

// historyReplayUndoRecord stores the exact pre-write mapping written before
// history-replay -apply mutates state.json so -undo can restore state in one step.
type historyReplayUndoRecord struct {
	Command         string                  `json:"command"`
	CreatedAt       string                  `json:"created_at"`
	Months          []string                `json:"months"`
	AddedIDs        []string                `json:"added_ids,omitempty"`
	PreviousEntries map[string]*entry.Entry `json:"previous_entries,omitempty"`
}

// historyReplayReport is the history-replay JSON document.
type historyReplayReport struct {
	Command      string                       `json:"command"`
	DryRun       bool                         `json:"dry_run"`
	Applied      bool                         `json:"applied,omitempty"`
	Undone       bool                         `json:"undone,omitempty"`
	Month        string                       `json:"month,omitempty"`
	Months       []string                     `json:"months,omitempty"`
	AsOf         string                       `json:"as_of,omitempty"`
	WillAdd      int                          `json:"will_add"`
	WillMerge    int                          `json:"will_merge"`
	WillSkip     int                          `json:"will_skip"`
	Added        int                          `json:"added,omitempty"`
	Merged       int                          `json:"merged,omitempty"`
	Skipped      int                          `json:"skipped,omitempty"`
	Restored     int                          `json:"restored,omitempty"`
	RemovedAdded int                          `json:"removed_added,omitempty"`
	UndoFile     string                       `json:"undo_file,omitempty"`
	Report       *history.ReplayMonthReport   `json:"report,omitempty"`
	MonthReports []*history.ReplayMonthReport `json:"month_reports,omitempty"`
	Note         string                       `json:"note,omitempty"`
}

type historyReplayCLIOptions struct {
	StateDir  string
	KBDir     string
	Month     string
	AllMonths bool
	AsOf      string
	Language  string
	Apply     bool
	UndoFile  string
	UndoOut   string
}

func cloneEntryJSON(e *entry.Entry) (*entry.Entry, error) {
	if e == nil {
		return nil, nil
	}
	b, err := json.Marshal(e)
	if err != nil {
		return nil, err
	}
	var cp entry.Entry
	if err := json.Unmarshal(b, &cp); err != nil {
		return nil, err
	}
	return &cp, nil
}

func writeJSONFileAtomic(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func checkOfflineMutationGuards(st *store.Store, cmd string) error {
	if pending, _ := st.LiveDelta().PendingUpTo(); len(pending) > 0 {
		return fmt.Errorf("refusing %s: %d pending event(s) in live-delta.jsonl; drain pending live-delta events first", cmd, len(pending))
	}
	if len(st.S.ClaimsReread) > 0 || len(st.S.ClaimsRereadBackups) > 0 {
		return fmt.Errorf("refusing %s: authoritative claims re-read state is non-empty (claims_reread=%d, claims_reread_backups=%d); complete or resume the daily pass first", cmd, len(st.S.ClaimsReread), len(st.S.ClaimsRereadBackups))
	}
	return nil
}

// historyReplayCmd: enkeep-memory history-replay -state <data dir> [-kb <kb dir>] (-month YYYY-MM | -all-months | -undo FILE) [-apply] [-undo-out FILE] [-as-of YYYY-MM-DD]
//
// Re-verifies and re-projects archived raw answers with ZERO model calls. Dry-run is
// the default: it prints exact will_add / will_merge / will_skip counts without writing
// state.json. With -apply it persists verified entries via Curator.Observe and writes a
// pre-write undo mapping so -undo restores state.json in one step.
func historyReplayCmd(args []string) error {
	fs := flag.NewFlagSet("history-replay", flag.ContinueOnError)
	stateDir := fs.String("state", "", "extension data directory containing the history/ sidecar")
	kbDir := fs.String("kb", "", "KB data directory for daily citation verification (optional; defaults to <state>/kb if present)")
	month := fs.String("month", "", "archive month to replay, YYYY-MM")
	allMonths := fs.Bool("all-months", false, "replay every archived month in chronological order")
	asOf := fs.String("as-of", "", "deterministic settlement day YYYY-MM-DD (default: the engine epoch default)")
	lang := fs.String("lang", "en", "contract language for wording checks (default: en)")
	dryRun := fs.Bool("dry-run", false, "preview add/merge/skip counts without writing state (default)")
	apply := fs.Bool("apply", false, "apply verified replay entries to state.json and write an undo file")
	undoFile := fs.String("undo", "", "restore state.json from a pre-write replay undo file")
	undoOut := fs.String("undo-out", "", "path to write the pre-write undo file when -apply is set")
	if err := fs.Parse(args); err != nil {
		return err
	}
	dir := strings.TrimSpace(*stateDir)
	if dir == "" {
		return fmt.Errorf("-state is required (the extension data directory)")
	}
	if *apply && *dryRun {
		return fmt.Errorf("-apply and -dry-run are mutually exclusive")
	}
	if strings.TrimSpace(*undoFile) != "" {
		if *apply || strings.TrimSpace(*month) != "" || *allMonths {
			return fmt.Errorf("-undo cannot be combined with -apply, -month, or -all-months")
		}
		rep, err := runHistoryReplayUndo(dir, strings.TrimSpace(*undoFile))
		if err != nil {
			return err
		}
		return printHistoryJSON(rep)
	}
	m := strings.TrimSpace(*month)
	if !*allMonths {
		if !historyCLIMonthRe.MatchString(m) {
			return fmt.Errorf("-month must be YYYY-MM (or pass -all-months), got %q", *month)
		}
	} else if m != "" {
		return fmt.Errorf("-month and -all-months are mutually exclusive")
	}
	asOfDay := strings.TrimSpace(*asOf)
	if asOfDay != "" {
		if _, err := time.Parse("2006-01-02", asOfDay); err != nil {
			return fmt.Errorf("-as-of must be YYYY-MM-DD: %w", err)
		}
	}
	rep, err := runHistoryReplayOpts(historyReplayCLIOptions{
		StateDir:  dir,
		KBDir:     strings.TrimSpace(*kbDir),
		Month:     m,
		AllMonths: *allMonths,
		AsOf:      asOfDay,
		Language:  strings.TrimSpace(*lang),
		Apply:     *apply,
		UndoOut:   strings.TrimSpace(*undoOut),
	})
	if err != nil {
		return err
	}
	return printHistoryJSON(rep)
}

func runHistoryReplay(stateDir, month, asOf string, dryRun bool) (*historyReplayReport, error) {
	return runHistoryReplayOpts(historyReplayCLIOptions{
		StateDir: stateDir,
		Month:    month,
		AsOf:     asOf,
		Language: "en",
		Apply:    false,
	})
}

func runHistoryReplayOpts(opts historyReplayCLIOptions) (*historyReplayReport, error) {
	dir := strings.TrimSpace(opts.StateDir)
	hs, err := history.Open(dir)
	if err != nil {
		return nil, fmt.Errorf("open history sidecar: %w", err)
	}
	st, err := store.Open(dir)
	if err != nil {
		return nil, fmt.Errorf("open state: %w", err)
	}
	if opts.Apply {
		if err := checkOfflineMutationGuards(st, "history-replay -apply"); err != nil {
			return nil, err
		}
	}

	months := []string{}
	if opts.AllMonths {
		arch, aerr := hs.RawArchive()
		if aerr != nil {
			return nil, fmt.Errorf("open raw archive: %w", aerr)
		}
		ms, merr := arch.Months()
		if merr != nil {
			return nil, fmt.Errorf("list archive months: %w", merr)
		}
		months = ms
	} else {
		months = []string{opts.Month}
	}

	var src kbsrc.Source
	var kbReader history.KBReader
	effectiveKB := strings.TrimSpace(opts.KBDir)
	if effectiveKB == "" {
		candidate := filepath.Join(dir, "kb")
		if info, serr := os.Stat(candidate); serr == nil && info.IsDir() {
			effectiveKB = candidate
		}
	}
	if effectiveKB != "" {
		fx, ferr := kbsrc.LoadFixture(effectiveKB)
		if ferr != nil {
			return nil, fmt.Errorf("load kb dir %s: %w", effectiveKB, ferr)
		}
		src = fx
		kbReader = history.NewKBSourceAdapter(fx)
	}
	lang := strings.TrimSpace(opts.Language)
	if lang == "" {
		lang = "en"
	}
	cur := &curate.Curator{St: st, Src: src, Lang: lang}
	bridge := curate.NewHistoryBridge(cur)
	pop := historySlotPopulation{st: st}

	monthReports := make([]*history.ReplayMonthReport, 0, len(months))
	var allEntries []*entry.Entry
	for _, m := range months {
		r, rerr := history.ReplayArchiveMonth(context.Background(), hs, m, history.ReplayOptions{
			AsOf:       opts.AsOf,
			Language:   lang,
			KB:         kbReader,
			Processor:  bridge,
			Population: pop,
		})
		if rerr != nil {
			return nil, fmt.Errorf("replay month %s: %w", m, rerr)
		}
		monthReports = append(monthReports, r)
		for _, p := range r.ProjectionsOut {
			allEntries = append(allEntries, p.Entries...)
		}
	}

	out := &historyReplayReport{
		Command: "history-replay",
		DryRun:  !opts.Apply,
		Applied: opts.Apply,
		Month:   opts.Month,
		Months:  months,
		AsOf:    opts.AsOf,
	}
	if len(monthReports) == 1 {
		out.Report = monthReports[0]
	} else if len(monthReports) > 1 {
		out.MonthReports = monthReports
	}

	if !opts.Apply {
		simulatedNew := map[string]bool{}
		for _, e := range allEntries {
			act, id := cur.ClassifyHistoryObserve(e)
			switch act {
			case curate.HistoryObserveAdd:
				if simulatedNew[id] {
					out.WillMerge++
				} else {
					simulatedNew[id] = true
					out.WillAdd++
				}
			case curate.HistoryObserveMerge:
				out.WillMerge++
			default:
				out.WillSkip++
			}
		}
		out.Note = "zero-model dry-run replay; state.json was not modified (pass -apply to write with an undo mapping)"
		return out, nil
	}

	undo := historyReplayUndoRecord{
		Command:         "history-replay",
		CreatedAt:       time.Now().UTC().Format(time.RFC3339),
		Months:          months,
		PreviousEntries: map[string]*entry.Entry{},
	}
	addedSet := map[string]bool{}
	dirtyIDs := map[string]bool{}

	st.Lock()
	for _, e := range allEntries {
		act, targetID := cur.ClassifyHistoryObserve(e)
		switch act {
		case curate.HistoryObserveSkip:
			out.WillSkip++
			out.Skipped++
			continue
		case curate.HistoryObserveAdd:
			out.WillAdd++
		case curate.HistoryObserveMerge:
			out.WillMerge++
			if !addedSet[targetID] {
				if _, saved := undo.PreviousEntries[targetID]; !saved {
					if prev := st.S.Entries[targetID]; prev != nil {
						cp, cerr := cloneEntryJSON(prev)
						if cerr != nil {
							st.Unlock()
							return nil, fmt.Errorf("snapshot pre-replay entry %s: %w", targetID, cerr)
						}
						undo.PreviousEntries[targetID] = cp
					}
				}
			}
		}
		observedID := cur.Observe(e, "history-replay")
		if observedID == "" {
			out.Skipped++
			continue
		}
		dirtyIDs[observedID] = true
		if act == curate.HistoryObserveAdd && !addedSet[observedID] {
			if _, hadPrev := undo.PreviousEntries[observedID]; !hadPrev {
				addedSet[observedID] = true
				undo.AddedIDs = append(undo.AddedIDs, observedID)
			}
			out.Added++
		} else {
			out.Merged++
		}
	}
	slices.Sort(undo.AddedIDs)
	dirtySlice := make([]string, 0, len(dirtyIDs))
	for id := range dirtyIDs {
		dirtySlice = append(dirtySlice, id)
	}
	slices.Sort(dirtySlice)
	st.MarkColdDirty(dirtySlice...)
	st.Unlock()

	undoPath := strings.TrimSpace(opts.UndoOut)
	if undoPath == "" {
		stamp := time.Now().UTC().Format("20060102T150405Z")
		undoPath = hs.Path("replay-undo-" + stamp + ".json")
	}
	if err := writeJSONFileAtomic(undoPath, undo); err != nil {
		return nil, fmt.Errorf("write replay undo file %s: %w", undoPath, err)
	}
	if err := st.Save(); err != nil {
		return nil, fmt.Errorf("save replayed state: %w", err)
	}
	out.UndoFile = undoPath
	out.Note = "zero-model replay applied via Curator.Observe; restore pre-write state with history-replay -state <dir> -undo <undo_file>"
	return out, nil
}

func runHistoryReplayUndo(stateDir, undoPath string) (*historyReplayReport, error) {
	dir := strings.TrimSpace(stateDir)
	b, err := os.ReadFile(undoPath)
	if err != nil {
		return nil, fmt.Errorf("read undo file: %w", err)
	}
	var undo historyReplayUndoRecord
	if err := json.Unmarshal(b, &undo); err != nil {
		return nil, fmt.Errorf("decode undo file: %w", err)
	}
	st, err := store.Open(dir)
	if err != nil {
		return nil, fmt.Errorf("open state: %w", err)
	}
	if err := checkOfflineMutationGuards(st, "history-replay -undo"); err != nil {
		return nil, err
	}

	dirty := make([]string, 0, len(undo.AddedIDs)+len(undo.PreviousEntries))
	removed := 0
	restored := 0
	st.Lock()
	for _, id := range undo.AddedIDs {
		if _, ok := st.S.Entries[id]; ok {
			delete(st.S.Entries, id)
			removed++
			dirty = append(dirty, id)
		}
	}
	for id, prev := range undo.PreviousEntries {
		cp, cerr := cloneEntryJSON(prev)
		if cerr != nil {
			st.Unlock()
			return nil, fmt.Errorf("clone restored entry %s: %w", id, cerr)
		}
		st.S.Entries[id] = cp
		restored++
		dirty = append(dirty, id)
	}
	slices.Sort(dirty)
	st.MarkColdDirty(dirty...)
	st.Unlock()

	if err := st.Save(); err != nil {
		return nil, fmt.Errorf("save restored state: %w", err)
	}
	return &historyReplayReport{
		Command:      "history-replay",
		DryRun:       false,
		Undone:       true,
		Months:       undo.Months,
		Restored:     restored,
		RemovedAdded: removed,
		UndoFile:     undoPath,
		Note:         "restored pre-replay state.json from undo file",
	}, nil
}
