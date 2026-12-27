package main

// Offline History Lane operational commands (default dry-run, explicit -apply):
//
//  1. history-replay             — zero-model replay with shared dry-run/apply computation
//                                  and coordinate-based delta -undo
//  2. history-clean-queue        — skip pending queue items that are missing or structurally
//                                  excluded (never clearing items already backed by extract-done)
//  3. history-reset-watermark    — reset per-chat discovery watermarks by source, chat, or all
//  4. history-audit-misattributed — audit and reversibly strip misattributed group-chat
//                                  history evidence across both hot and cold tiers
//
// Operational safety invariants shared across all four commands:
//  - Dry-run opens store.OpenWithOptions(..., ReadOnly: true) and history.OpenReadOnly,
//    writing 0 bytes to disk and leaving the state directory byte-for-byte identical.
//  - Writable operations (-apply / -undo) acquire an exclusive flock on
//    enkeep-memory.serve.lock (failing immediately if serve or another offline tool holds it),
//    refuse if live-delta.jsonl or ClaimsReread state is non-empty, load both hot and cold
//    tiers together, compute mutations before writing, and write + fsync a non-colliding
//    delta undo manifest before mutating any entry or event log.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/curate"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/history"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/kbsrc"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/norm"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/store"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/voice"
)

// --- Shared offline session, guards, and fsynced undo-manifest pipeline ---

type offlineHistorySession struct {
	dir         string
	writable    bool
	serveLock   *os.File
	st          *store.Store
	hs          *history.Store
	releaseCold func()
}

func openOfflineHistorySession(stateDir, cmd string, writable, needStore bool) (*offlineHistorySession, error) {
	dir := strings.TrimSpace(stateDir)
	if dir == "" {
		return nil, fmt.Errorf("-state is required (the extension data directory)")
	}
	sess := &offlineHistorySession{dir: dir, writable: writable}
	cleanup := func() {
		sess.Close()
	}

	if writable {
		lock, err := acquireServeExclusiveLock(dir)
		if err != nil {
			return nil, fmt.Errorf("refusing %s: %w", cmd, err)
		}
		sess.serveLock = lock
	}

	if needStore {
		var (
			st  *store.Store
			err error
		)
		if writable {
			st, err = store.Open(dir)
		} else {
			st, err = store.OpenWithOptions(dir, store.OpenOptions{ReadOnly: true})
		}
		if err != nil {
			cleanup()
			return nil, fmt.Errorf("open state: %w", err)
		}
		sess.st = st
		if writable {
			if err := checkOfflineMutationGuards(st, cmd); err != nil {
				cleanup()
				return nil, err
			}
			st.Lock()
			rel, cerr := st.AcquireCold()
			st.Unlock()
			if cerr != nil {
				cleanup()
				return nil, fmt.Errorf("load cold tier: %w", cerr)
			}
			sess.releaseCold = rel
		} else {
			st.Lock()
			cerr := st.LoadColdReadOnly()
			st.Unlock()
			if cerr != nil {
				cleanup()
				return nil, fmt.Errorf("load cold tier read-only: %w", cerr)
			}
		}
	}

	var (
		hs  *history.Store
		err error
	)
	if writable {
		hs, err = history.Open(dir)
	} else {
		hs, err = history.OpenReadOnly(dir)
	}
	if err != nil {
		cleanup()
		return nil, fmt.Errorf("open history sidecar: %w", err)
	}
	sess.hs = hs
	return sess, nil
}

// commitAndSave flushes dirty hot+cold entries (re-tiering when a cold tier exists)
// and saves state.json durably.
func (s *offlineHistorySession) commitAndSave(dirtyIDs []string) error {
	if s == nil || s.st == nil || !s.writable {
		return nil
	}
	s.st.Lock()
	defer s.st.Unlock()
	if len(dirtyIDs) > 0 {
		cp := append([]string(nil), dirtyIDs...)
		slices.Sort(cp)
		s.st.MarkColdDirty(cp...)
	}
	if s.releaseCold != nil {
		rel := s.releaseCold
		s.releaseCold = nil
		rel()
		if err := s.st.ColdErr(); err != nil {
			return fmt.Errorf("retier cold tier: %w", err)
		}
	}
	return s.st.Save()
}

func (s *offlineHistorySession) Close() {
	if s == nil {
		return
	}
	if s.releaseCold != nil && s.st != nil {
		s.st.Lock()
		rel := s.releaseCold
		s.releaseCold = nil
		rel()
		s.st.Unlock()
	}
	if s.serveLock != nil {
		releaseServeLock(s.serveLock)
		s.serveLock = nil
	}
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

func resolveOfflineKBDir(stateDir, kbDir string) (string, error) {
	if k := strings.TrimSpace(kbDir); k != "" {
		fi, err := os.Stat(k)
		if err != nil || !fi.IsDir() {
			return "", fmt.Errorf("KB directory %q does not exist or is not a directory", k)
		}
		return k, nil
	}
	def := filepath.Join(strings.TrimSpace(stateDir), "kb")
	fi, err := os.Stat(def)
	if err != nil || !fi.IsDir() {
		return "", fmt.Errorf("KB directory not found at default path %q; pass -kb <dir>", def)
	}
	return def, nil
}

func randomHexSuffix(nBytes int) string {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

func syncDirectory(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// writeUndoManifestSynced creates and fsyncs a non-colliding undo manifest BEFORE
// any entry or event log write occurs. When explicitPath is empty, it allocates a
// unique filename under <history>/undo/ with O_CREATE|O_EXCL so concurrent or
// same-second invocations can never overwrite an earlier manifest.
func writeUndoManifestSynced(hs *history.Store, prefix, explicitPath string, payload any) (string, error) {
	b, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return "", err
	}
	b = append(b, '\n')

	target := strings.TrimSpace(explicitPath)
	if target == "" {
		undoDir := hs.Path("undo")
		if err := os.MkdirAll(undoDir, 0o700); err != nil {
			return "", err
		}
		for attempt := 0; attempt < 8; attempt++ {
			name := fmt.Sprintf("%s-%s-%s.json", prefix, time.Now().UTC().Format("20060102T150405.000000000Z"), randomHexSuffix(4))
			cand := filepath.Join(undoDir, name)
			f, ferr := os.OpenFile(cand, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
			if errors.Is(ferr, os.ErrExist) {
				continue
			}
			if ferr != nil {
				return "", ferr
			}
			if _, werr := f.Write(b); werr != nil {
				_ = f.Close()
				_ = os.Remove(cand)
				return "", werr
			}
			if serr := f.Sync(); serr != nil {
				_ = f.Close()
				_ = os.Remove(cand)
				return "", serr
			}
			if cerr := f.Close(); cerr != nil {
				_ = os.Remove(cand)
				return "", cerr
			}
			if derr := syncDirectory(undoDir); derr != nil {
				return "", derr
			}
			return cand, nil
		}
		return "", fmt.Errorf("failed to allocate unique undo manifest under %s", undoDir)
	}

	parent := filepath.Dir(target)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(parent, ".undo-tmp-*")
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return "", err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return "", err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return "", err
	}
	if err := os.Rename(tmpName, target); err != nil {
		_ = os.Remove(tmpName)
		return "", err
	}
	if err := syncDirectory(parent); err != nil {
		return "", err
	}
	return target, nil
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

// cloneStoreForSimulation creates a pure in-memory store clone (Dir="", NoEvents=true)
// containing all hot+cold entries and metadata from st so dry-run and -apply run
// the exact same Curator.Observe code path with zero drift and zero disk writes.
func cloneStoreForSimulation(st *store.Store) (*store.Store, error) {
	if st == nil || st.S == nil {
		return nil, errors.New("simulation store requires loaded state")
	}
	simState := &store.State{
		Version:          st.S.Version,
		Entries:          make(map[string]*entry.Entry, len(st.S.Entries)),
		Tombstones:       slices.Clone(st.S.Tombstones),
		Switches:         map[string]entry.SwitchSetting{},
		Contacts:         map[string]*entry.Contact{},
		ForgottenSources: map[string]uint64{},
	}
	for k, v := range st.S.Switches {
		simState.Switches[k] = v
	}
	for k, v := range st.S.Contacts {
		if v != nil {
			cp := *v
			simState.Contacts[k] = &cp
		}
	}
	for k, v := range st.S.ForgottenSources {
		simState.ForgottenSources[k] = v
	}
	for id, e := range st.S.Entries {
		if e == nil {
			continue
		}
		cp, err := cloneEntryJSON(e)
		if err != nil {
			return nil, fmt.Errorf("clone entry %s: %w", id, err)
		}
		// Ensure full evidence is hydrated on the clone (State.EntryEvidence handles lazy mode).
		if evs := st.S.EntryEvidence(e); len(evs) > 0 {
			setClonedEvidence(cp, evs)
		}
		simState.Entries[id] = cp
	}
	return &store.Store{S: simState, NoEvents: true, Now: time.Now}, nil
}

func setClonedEvidence(e *entry.Entry, evs []entry.Evidence) {
	e.Evidence = slices.Clone(evs)
}

func makeStripCompensatingEvent(id string, e *entry.Entry, res history.StripEvidenceResult, run, detail, now string) entry.Event {
	if res.DeleteEntry {
		del := true
		return entry.Event{
			V:      entry.EventVersionV2,
			At:     now,
			Run:    run,
			Kind:   entry.EvUser,
			Entry:  id,
			Detail: detail,
			Patch:  entry.MarshalPatch(&entry.EventPatch{Deleted: &del, EvClear: true}),
		}
	}
	p := &entry.EventPatch{
		KeepUpdated: true,
		Recount:     true,
	}
	if e != nil {
		if e.Claims != nil {
			p.ClSet = e.Claims.Clone()
		}
		evs := slices.Clone(entryEvidenceSliceOffline(e))
		if len(evs) == 0 {
			p.EvClear = true
		} else {
			p.EvSet = evs
		}
		if e.First != "" {
			p.First = entry.StrPtr(e.First)
		}
		if e.Last != "" {
			p.Last = entry.StrPtr(e.Last)
		}
	}
	return entry.Event{
		V:      entry.EventVersionV2,
		At:     now,
		Run:    run,
		Kind:   entry.EvObserve,
		Entry:  id,
		Detail: detail,
		Patch:  entry.MarshalPatch(p),
	}
}

func entryEvidenceSliceOffline(e *entry.Entry) []entry.Evidence {
	if e == nil {
		return nil
	}
	return e.Evidence
}

// --- 1. history-replay (shared dry-run / -apply computation + coordinate delta -undo) ---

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

type historyReplayUndoManifest struct {
	Version       int                                `json:"version"`
	Command       string                             `json:"command"`
	CreatedAt     string                             `json:"created_at"`
	Months        []string                           `json:"months"`
	AddedEntryIDs []string                           `json:"added_entry_ids,omitempty"`
	AddedEvidence map[string][]history.EvidenceCoord `json:"added_evidence,omitempty"`
}

type replayPlanResult struct {
	WillAdd       int
	WillMerge     int
	WillSkip      int
	AddedEntryIDs []string
	AddedEvidence map[string][]history.EvidenceCoord
}

// runReplayObservePass runs Curator.Observe over every projected entry in order,
// recording the exact delta (newly added entry IDs and newly appended evidence
// coordinates per entry). Used identically by dry-run (on an in-memory clone) and
// by -apply (on the live locked store) so simulation and execution cannot drift.
func runReplayObservePass(st *store.Store, cur *curate.Curator, entries []*entry.Entry, runLabel string) replayPlanResult {
	res := replayPlanResult{
		AddedEvidence: map[string][]history.EvidenceCoord{},
	}
	preExisting := make(map[string]bool, len(st.S.Entries))
	knownCoords := make(map[string]map[history.EvidenceCoord]bool, len(st.S.Entries))
	for id, existing := range st.S.Entries {
		preExisting[id] = true
		if existing != nil {
			cm := make(map[history.EvidenceCoord]bool)
			for _, ev := range st.S.EntryEvidence(existing) {
				cm[history.CoordOf(ev)] = true
			}
			knownCoords[id] = cm
		}
	}

	addedSet := map[string]bool{}
	seenDeltaByID := map[string]map[history.EvidenceCoord]bool{}

	for _, rawEntry := range entries {
		if rawEntry == nil {
			continue
		}
		cp, err := cloneEntryJSON(rawEntry)
		if err != nil {
			res.WillSkip++
			continue
		}

		id := cur.Observe(cp, runLabel)
		if id == "" {
			res.WillSkip++
			continue
		}

		target := st.S.Entries[id]
		if target == nil {
			res.WillSkip++
			continue
		}
		if seenDeltaByID[id] == nil {
			seenDeltaByID[id] = map[history.EvidenceCoord]bool{}
		}
		if knownCoords[id] == nil {
			knownCoords[id] = map[history.EvidenceCoord]bool{}
		}

		if !preExisting[id] {
			isFirstCreation := !addedSet[id]
			if isFirstCreation {
				addedSet[id] = true
				res.AddedEntryIDs = append(res.AddedEntryIDs, id)
				res.WillAdd++
			}
			var newlyAdded int
			for _, ev := range st.S.EntryEvidence(target) {
				c := history.CoordOf(ev)
				if !knownCoords[id][c] {
					knownCoords[id][c] = true
					if !seenDeltaByID[id][c] {
						seenDeltaByID[id][c] = true
						res.AddedEvidence[id] = append(res.AddedEvidence[id], c)
						newlyAdded++
					}
				}
			}
			if !isFirstCreation {
				if newlyAdded > 0 {
					res.WillMerge++
				} else {
					res.WillSkip++
				}
			}
			continue
		}

		// Merged into an existing entry: record ONLY the newly added evidence coordinates.
		var delta []history.EvidenceCoord
		for _, ev := range st.S.EntryEvidence(target) {
			c := history.CoordOf(ev)
			if !knownCoords[id][c] {
				knownCoords[id][c] = true
				if !seenDeltaByID[id][c] {
					seenDeltaByID[id][c] = true
					delta = append(delta, c)
				}
			}
		}
		if len(delta) > 0 {
			res.AddedEvidence[id] = append(res.AddedEvidence[id], delta...)
			res.WillMerge++
		} else {
			res.WillSkip++
		}
	}
	sort.Strings(res.AddedEntryIDs)
	return res
}

func runHistoryReplayOpts(opts historyReplayCLIOptions) (*historyReplayReport, error) {
	if strings.TrimSpace(opts.UndoFile) != "" {
		return runHistoryReplayUndo(opts.StateDir, strings.TrimSpace(opts.UndoFile))
	}

	effKB, err := resolveOfflineKBDir(opts.StateDir, opts.KBDir)
	if err != nil {
		return nil, err
	}
	fx, err := kbsrc.LoadFixture(effKB)
	if err != nil {
		return nil, fmt.Errorf("load kb dir %s: %w", effKB, err)
	}
	kbReader := history.NewKBSourceAdapter(fx)

	sess, err := openOfflineHistorySession(opts.StateDir, "history-replay", opts.Apply, true)
	if err != nil {
		return nil, err
	}
	defer sess.Close()

	lang := strings.TrimSpace(opts.Language)
	if lang == "" {
		lang = "en"
	}

	months := []string{}
	if opts.AllMonths {
		arch, aerr := sess.hs.RawArchive()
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

	curForReplay := &curate.Curator{Src: fx, St: sess.st, Cfg: curate.Defaults(), Lang: lang}
	bridge := curate.NewHistoryBridge(curForReplay)
	pop := historySlotPopulation{st: sess.st}

	var (
		monthReports []*history.ReplayMonthReport
		allEntries   []*entry.Entry
	)
	for _, m := range months {
		r, rerr := history.ReplayArchiveMonth(context.Background(), sess.hs, m, history.ReplayOptions{
			AsOf:       opts.AsOf,
			Population: pop,
			KB:         kbReader,
			Processor:  bridge,
			Language:   lang,
		})
		if rerr != nil {
			return nil, fmt.Errorf("replay month %s: %w", m, rerr)
		}
		monthReports = append(monthReports, r)
		for _, proj := range r.ProjectionsOut {
			allEntries = append(allEntries, proj.Entries...)
		}
	}

	// Compute exact plan on an in-memory simulation store (shared path for dry-run AND -apply).
	sess.st.Lock()
	simSt, serr := cloneStoreForSimulation(sess.st)
	sess.st.Unlock()
	if serr != nil {
		return nil, fmt.Errorf("prepare replay simulation: %w", serr)
	}
	simCur := &curate.Curator{Src: fx, St: simSt, Cfg: curate.Defaults(), Lang: lang}
	plan := runReplayObservePass(simSt, simCur, allEntries, "history-replay-plan")

	rep := &historyReplayReport{
		Command:      "history-replay",
		DryRun:       !opts.Apply,
		Applied:      opts.Apply,
		Month:        opts.Month,
		Months:       months,
		AsOf:         opts.AsOf,
		WillAdd:      plan.WillAdd,
		WillMerge:    plan.WillMerge,
		WillSkip:     plan.WillSkip,
		MonthReports: monthReports,
	}
	if len(monthReports) == 1 {
		rep.Report = monthReports[0]
	}

	if !opts.Apply {
		rep.Note = "zero-model read-only dry-run; no state was written (pass -apply to commit with a delta undo manifest)"
		return rep, nil
	}

	if plan.WillAdd == 0 && plan.WillMerge == 0 {
		rep.Skipped = plan.WillSkip
		rep.Note = "no entries to add or merge; state.json was not modified"
		return rep, nil
	}

	// Write & fsync the delta undo manifest BEFORE any entry or event write.
	manifest := historyReplayUndoManifest{
		Version:       1,
		Command:       "history-replay",
		CreatedAt:     time.Now().UTC().Format(time.RFC3339),
		Months:        months,
		AddedEntryIDs: plan.AddedEntryIDs,
		AddedEvidence: plan.AddedEvidence,
	}
	undoPath, uerr := writeUndoManifestSynced(sess.hs, "replay-undo", opts.UndoOut, manifest)
	if uerr != nil {
		return nil, fmt.Errorf("write replay undo manifest: %w", uerr)
	}

	// Apply the exact same Curator.Observe pass to the live locked store.
	sess.st.Lock()
	liveCur := &curate.Curator{Src: fx, St: sess.st, Cfg: curate.Defaults(), Lang: lang}
	applied := runReplayObservePass(sess.st, liveCur, allEntries, "history-replay")
	sess.st.Unlock()

	dirtySet := map[string]bool{}
	for _, id := range applied.AddedEntryIDs {
		dirtySet[id] = true
	}
	for id := range applied.AddedEvidence {
		dirtySet[id] = true
	}
	dirtyIDs := make([]string, 0, len(dirtySet))
	for id := range dirtySet {
		dirtyIDs = append(dirtyIDs, id)
	}

	if err := sess.commitAndSave(dirtyIDs); err != nil {
		return nil, fmt.Errorf("commit replayed state: %w", err)
	}

	rep.Added = applied.WillAdd
	rep.Merged = applied.WillMerge
	rep.Skipped = applied.WillSkip
	rep.UndoFile = undoPath
	rep.Note = "applied zero-model replay with pre-write fsynced delta undo manifest; restore with history-replay -state <dir> -undo <undo_file>"
	return rep, nil
}

// runHistoryReplayUndo reverses ONLY the recorded delta (added entry IDs and added
// history evidence coordinates) using the shared history.StripEntryEvidenceCoords
// core so subsequent user edits, daily observations, or a second replay survive.
func runHistoryReplayUndo(stateDir, undoPath string) (*historyReplayReport, error) {
	b, err := os.ReadFile(undoPath)
	if err != nil {
		return nil, fmt.Errorf("read undo manifest: %w", err)
	}
	var manifest historyReplayUndoManifest
	if err := json.Unmarshal(b, &manifest); err != nil {
		return nil, fmt.Errorf("decode undo manifest: %w", err)
	}

	sess, err := openOfflineHistorySession(stateDir, "history-replay -undo", true, true)
	if err != nil {
		return nil, err
	}
	defer sess.Close()

	addedSet := make(map[string]bool, len(manifest.AddedEntryIDs))
	for _, id := range manifest.AddedEntryIDs {
		addedSet[id] = true
	}
	allIDsSet := make(map[string]bool, len(manifest.AddedEntryIDs)+len(manifest.AddedEvidence))
	for _, id := range manifest.AddedEntryIDs {
		allIDsSet[id] = true
	}
	for id := range manifest.AddedEvidence {
		allIDsSet[id] = true
	}
	allIDs := make([]string, 0, len(allIDsSet))
	for id := range allIDsSet {
		allIDs = append(allIDs, id)
	}
	sort.Strings(allIDs)

	now := time.Now().UTC().Format(time.RFC3339)
	var (
		evs          []entry.Event
		dirtyIDs     []string
		removedAdded int
		restored     int
	)

	sess.st.Lock()
	for _, id := range allIDs {
		e := sess.st.S.Entries[id]
		if e == nil {
			continue
		}
		coords := make(map[history.EvidenceCoord]bool, len(manifest.AddedEvidence[id]))
		for _, c := range manifest.AddedEvidence[id] {
			coords[c] = true
		}
		deleteIfEmpty := addedSet[id] && !entry.IsTrueUserOwned(e)
		sr := history.StripEntryEvidenceCoords(e, func(ev entry.Evidence) bool {
			return ev.Era == entry.EraHistory && coords[history.CoordOf(ev)]
		}, "", deleteIfEmpty)
		if !sr.Changed {
			continue
		}
		if sr.DeleteEntry {
			delete(sess.st.S.Entries, id)
			removedAdded++
		} else {
			restored++
		}
		dirtyIDs = append(dirtyIDs, id)
		evs = append(evs, makeStripCompensatingEvent(id, e, sr, "history-replay-undo", "history replay delta undo", now))
	}
	if len(evs) > 0 {
		if aerr := sess.st.AppendEvents(evs...); aerr != nil {
			sess.st.Unlock()
			return nil, fmt.Errorf("append replay undo events: %w", aerr)
		}
	}
	sess.st.Unlock()

	if err := sess.commitAndSave(dirtyIDs); err != nil {
		return nil, fmt.Errorf("save replay undo state: %w", err)
	}

	return &historyReplayReport{
		Command:      "history-replay",
		DryRun:       false,
		Undone:       true,
		Months:       manifest.Months,
		Restored:     restored,
		RemovedAdded: removedAdded,
		UndoFile:     undoPath,
		Note:         "delta-undid replay using recorded evidence coordinates while preserving subsequent edits and daily observations",
	}, nil
}

// --- 2. history-clean-queue ---

type historyCleanQueueReport struct {
	Command           string `json:"command"`
	DryRun            bool   `json:"dry_run"`
	Applied           bool   `json:"applied,omitempty"`
	PendingScanned    int    `json:"pending_scanned"`
	PreservedHasDone  int    `json:"preserved_has_done"`
	MatchedMissingDay int    `json:"matched_missing_day"`
	MatchedBot        int    `json:"matched_bot"`
	MatchedGroupNoOwn int    `json:"matched_group_no_owner"`
	MatchedShort      int    `json:"matched_short_fragment"`
	Skipped           int    `json:"skipped"`
	DayFPCleared      int    `json:"dayfp_cleared"`
	Note              string `json:"note,omitempty"`
}

func historyCleanQueueCmd(args []string) error {
	fs := flag.NewFlagSet("history-clean-queue", flag.ContinueOnError)
	stateDir := fs.String("state", "", "extension data directory containing the history/ sidecar")
	kbDir := fs.String("kb", "", "KB data directory (defaults to <state>/kb if present)")
	apply := fs.Bool("apply", false, "skip matched pending queue items (default is dry-run)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*stateDir) == "" {
		return fmt.Errorf("-state is required (the extension data directory)")
	}
	rep, err := runHistoryCleanQueue(*stateDir, *kbDir, *apply)
	if err != nil {
		return err
	}
	return printHistoryJSON(rep)
}

type cleanQueueAction struct {
	item       history.QueueItem
	reason     string
	clearDayFP bool
}

func runHistoryCleanQueue(stateDir, kbDir string, apply bool) (*historyCleanQueueReport, error) {
	effKB, err := resolveOfflineKBDir(stateDir, kbDir)
	if err != nil {
		return nil, err
	}
	fx, err := kbsrc.LoadFixture(effKB)
	if err != nil {
		return nil, fmt.Errorf("load kb dir %s: %w", effKB, err)
	}

	sess, err := openOfflineHistorySession(stateDir, "history-clean-queue", apply, false)
	if err != nil {
		return nil, err
	}
	defer sess.Close()

	ctx := context.Background()
	kbReader := history.NewKBSourceAdapter(fx)
	admCfg := history.StructuralAdmissionConfig{}

	q := sess.hs.TypedQueue()
	pending, err := q.Pending()
	if err != nil {
		return nil, fmt.Errorf("load pending queue: %w", err)
	}
	doneStore := sess.hs.ExtractDone()
	kindCache := map[string]string{}
	getKind := func(chat string) string {
		if k, ok := kindCache[chat]; ok {
			return k
		}
		var k string
		if meta, merr := kbReader.GetChatMeta(ctx, chat); merr == nil {
			k = meta.Kind
		}
		kindCache[chat] = k
		return k
	}

	rep := &historyCleanQueueReport{
		Command: "history-clean-queue",
		DryRun:  !apply,
		Applied: apply,
	}

	var (
		actions   []cleanQueueAction
		packCands []history.PackedDay
	)
	for _, it := range pending {
		if it.Era != history.EraHistory {
			continue
		}
		rep.PendingScanned++
		// Always check done.Has(key) FIRST so items already backed by an archive
		// (eligible for zero-model replay) are never cleared from the queue.
		hasDone, herr := doneStore.Has(history.QueueKey(it.Chat, it.Day, it.Fingerprint))
		if herr != nil {
			return nil, fmt.Errorf("check extract-done %s/%s: %w", it.Chat, it.Day, herr)
		}
		if hasDone {
			rep.PreservedHasDone++
			continue
		}

		day, derr := kbReader.ReadDay(ctx, it.Chat, it.Day)
		if derr != nil {
			if errors.Is(derr, history.ErrDayNotFound) {
				rep.MatchedMissingDay++
				actions = append(actions, cleanQueueAction{
					item:       it,
					reason:     history.SkipReasonDayNotFound,
					clearDayFP: true,
				})
				continue
			}
			return nil, fmt.Errorf("read day %s/%s: %w", it.Chat, it.Day, derr)
		}

		kind := getKind(it.Chat)
		if admit, reason := history.AdmitDayStructuralPrePack(kind, day, admCfg); !admit {
			switch reason {
			case "structural:bot_chat":
				rep.MatchedBot++
			case "structural:group_no_owner_speech":
				rep.MatchedGroupNoOwn++
			}
			actions = append(actions, cleanQueueAction{item: it, reason: reason})
			continue
		}

		packCands = append(packCands, history.PackedDay{
			Ranked: history.RankedQueueItem{Item: it},
			Day:    day,
			Tokens: history.EstimateDayBodyTokens(day),
		})
	}

	// Match the executor's packed-batch short-fragment threshold so consecutive
	// short DM days that pack above threshold are never wrongly cleared.
	for _, b := range history.PackChatDays(packCands, history.DefaultPackTargetBodyTokens, history.DefaultPackMaxSpanDays) {
		kind := getKind(b.Chat)
		kbDays := make([]history.KBDay, len(b.Days))
		for i, d := range b.Days {
			kbDays[i] = d.Day
		}
		if admit, reason := history.AdmitBatchStructural(kind, kbDays, admCfg); !admit {
			for _, d := range b.Days {
				rep.MatchedShort++
				actions = append(actions, cleanQueueAction{item: d.Ranked.Item, reason: reason})
			}
		}
	}

	if !apply {
		rep.Note = "dry-run only; queue.jsonl was not modified (pass -apply to execute)"
		return rep, nil
	}

	fpCache := history.NewDayFPCache(sess.hs)
	now := time.Now().UTC()
	for _, act := range actions {
		if serr := q.Skip(act.item, act.reason); serr != nil {
			return nil, fmt.Errorf("skip item %s/%s: %w", act.item.Chat, act.item.Day, serr)
		}
		rep.Skipped++
		if act.clearDayFP {
			if cerr := fpCache.Clear(act.item.Chat, act.item.Day, now); cerr != nil {
				return nil, fmt.Errorf("clear dayfp %s/%s: %w", act.item.Chat, act.item.Day, cerr)
			}
			rep.DayFPCleared++
		}
	}
	rep.Note = "applied queue cleanup; items with extract-done preserved and missing-day skips cleared dayfp"
	return rep, nil
}

// --- 3. history-reset-watermark ---

type historyResetWatermarkReport struct {
	Command        string `json:"command"`
	DryRun         bool   `json:"dry_run"`
	Applied        bool   `json:"applied,omitempty"`
	TotalChats     int    `json:"total_chats"`
	MatchedChats   int    `json:"matched_chats"`
	RemainingChats int    `json:"remaining_chats"`
	Reset          int    `json:"reset"`
	Note           string `json:"note,omitempty"`
}

func historyResetWatermarkCmd(args []string) error {
	fs := flag.NewFlagSet("history-reset-watermark", flag.ContinueOnError)
	stateDir := fs.String("state", "", "extension data directory containing the history/ sidecar")
	source := fs.String("source", "", "reset watermarks matching this KB source (case-insensitive)")
	chats := fs.String("chat", "", "comma-separated chat IDs to reset")
	all := fs.Bool("all", false, "reset every chat watermark in history/watermark.json")
	apply := fs.Bool("apply", false, "persist watermark reset (default is dry-run)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*stateDir) == "" {
		return fmt.Errorf("-state is required (the extension data directory)")
	}
	var chatList []string
	for _, p := range strings.Split(*chats, ",") {
		if s := strings.TrimSpace(p); s != "" {
			chatList = append(chatList, s)
		}
	}
	if strings.TrimSpace(*source) == "" && len(chatList) == 0 && !*all {
		return fmt.Errorf("specify at least one selector: -source, -chat, or -all")
	}
	rep, err := runHistoryResetWatermark(*stateDir, strings.TrimSpace(*source), chatList, *all, *apply)
	if err != nil {
		return err
	}
	return printHistoryJSON(rep)
}

func runHistoryResetWatermark(stateDir, source string, chats []string, all, apply bool) (*historyResetWatermarkReport, error) {
	sess, err := openOfflineHistorySession(stateDir, "history-reset-watermark", apply, false)
	if err != nil {
		return nil, err
	}
	defer sess.Close()

	wms, err := sess.hs.Watermarks().Load()
	if err != nil {
		return nil, fmt.Errorf("load watermarks: %w", err)
	}
	chatSet := map[string]bool{}
	for _, c := range chats {
		chatSet[strings.TrimSpace(c)] = true
	}
	remaining := make(map[string]history.ChatWatermark, len(wms))
	matched := 0
	for id, wm := range wms {
		hit := all
		if !hit && len(chatSet) > 0 && chatSet[id] {
			hit = true
		}
		if !hit && source != "" && strings.EqualFold(strings.TrimSpace(wm.Source), source) {
			hit = true
		}
		if hit {
			matched++
		} else {
			remaining[id] = wm
		}
	}
	rep := &historyResetWatermarkReport{
		Command:        "history-reset-watermark",
		DryRun:         !apply,
		Applied:        apply,
		TotalChats:     len(wms),
		MatchedChats:   matched,
		RemainingChats: len(remaining),
	}
	if apply && matched > 0 {
		if err := sess.hs.Watermarks().Save(remaining); err != nil {
			return nil, fmt.Errorf("save reset watermarks: %w", err)
		}
		rep.Reset = matched
		rep.Note = "watermark reset persisted; next discovery pass will rescan matched chats"
	} else if apply {
		rep.Note = "no matching watermarks found; nothing changed"
	} else {
		rep.Note = "dry-run only; watermark.json was not modified (pass -apply to execute)"
	}
	return rep, nil
}

// --- 4. history-audit-misattributed ---

type misattributedEntryItem struct {
	EntryID       string                  `json:"entry_id"`
	Facet         string                  `json:"facet"`
	Action        string                  `json:"action"` // withdraw_entry | trim_evidence
	FlaggedCoords []history.EvidenceCoord `json:"flagged_coords"`
	TotalEvidence int                     `json:"total_evidence"`
}

type misattributedUndoManifest struct {
	Version          int                         `json:"version"`
	Command          string                      `json:"command"`
	CreatedAt        string                      `json:"created_at"`
	WithdrawnEntries map[string]*entry.Entry     `json:"withdrawn_entries,omitempty"`
	StrippedEvidence map[string][]entry.Evidence `json:"stripped_evidence,omitempty"`
}

type historyAuditMisattributedReport struct {
	Command          string                   `json:"command"`
	DryRun           bool                     `json:"dry_run"`
	Applied          bool                     `json:"applied,omitempty"`
	Undone           bool                     `json:"undone,omitempty"`
	ScannedEntries   int                      `json:"scanned_entries"`
	FlaggedEntries   int                      `json:"flagged_entries"`
	FlaggedEvidence  int                      `json:"flagged_evidence"`
	WithdrawnEntries int                      `json:"withdrawn_entries,omitempty"`
	TrimmedEntries   int                      `json:"trimmed_entries,omitempty"`
	RestoredEntries  int                      `json:"restored_entries,omitempty"`
	UndoFile         string                   `json:"undo_file,omitempty"`
	Items            []misattributedEntryItem `json:"items"`
	Note             string                   `json:"note,omitempty"`
}

func historyAuditMisattributedCmd(args []string) error {
	fs := flag.NewFlagSet("history-audit-misattributed", flag.ContinueOnError)
	stateDir := fs.String("state", "", "extension data directory containing state.json")
	kbDir := fs.String("kb", "", "KB data directory (defaults to <state>/kb if present)")
	apply := fs.Bool("apply", false, "withdraw/trim flagged misattributed history evidence (default is dry-run)")
	undoFile := fs.String("undo", "", "restore entries from a prior history-audit-misattributed undo manifest")
	undoOut := fs.String("undo-out", "", "path to write the pre-write undo manifest when -apply is set")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*stateDir) == "" {
		return fmt.Errorf("-state is required (the extension data directory)")
	}
	if strings.TrimSpace(*undoFile) != "" {
		if *apply {
			return fmt.Errorf("-undo and -apply are mutually exclusive")
		}
		rep, err := runHistoryAuditMisattributedUndo(*stateDir, strings.TrimSpace(*undoFile))
		if err != nil {
			return err
		}
		return printHistoryJSON(rep)
	}
	rep, err := runHistoryAuditMisattributed(*stateDir, *kbDir, *apply, strings.TrimSpace(*undoOut))
	if err != nil {
		return err
	}
	return printHistoryJSON(rep)
}

func isSelfAttributedFacet(e *entry.Entry) bool {
	if e == nil {
		return false
	}
	switch e.Facet {
	case entry.Persona, entry.Workflow, entry.Judgement, entry.Interaction:
		return true
	case entry.World:
		return strings.EqualFold(strings.TrimSpace(e.Subject), "self")
	}
	return false
}

func chatIDFromEvidenceRef(ref string) string {
	r := strings.TrimSpace(ref)
	if strings.HasPrefix(r, "chats/") {
		return strings.TrimPrefix(r, "chats/")
	}
	return ""
}

type auditStripPlan struct {
	id           string
	flaggedSet   map[history.EvidenceCoord]bool
	flaggedList  []history.EvidenceCoord
	removedRows  []entry.Evidence
	willWithdraw bool
}

func runHistoryAuditMisattributed(stateDir, kbDir string, apply bool, undoOut string) (*historyAuditMisattributedReport, error) {
	effKB, err := resolveOfflineKBDir(stateDir, kbDir)
	if err != nil {
		return nil, err
	}
	fx, err := kbsrc.LoadFixture(effKB)
	if err != nil {
		return nil, fmt.Errorf("load kb dir %s: %w", effKB, err)
	}

	sess, err := openOfflineHistorySession(stateDir, "history-audit-misattributed", apply, true)
	if err != nil {
		return nil, err
	}
	defer sess.Close()

	ctx := context.Background()
	kbReader := history.NewKBSourceAdapter(fx)

	// Cache chat kinds and parsed lines (using strict RoleUser after voice.Relabel;
	// never display names or literal "me").
	kindCache := map[string]string{}
	dayCache := map[string]map[int]norm.Line{}
	isGroupNonOwnerLine := func(chatID, day string, origN int) bool {
		k, hasK := kindCache[chatID]
		if !hasK {
			if meta, merr := kbReader.GetChatMeta(ctx, chatID); merr == nil {
				k = meta.Kind
			}
			kindCache[chatID] = k
		}
		if !strings.EqualFold(strings.TrimSpace(k), "group") {
			return false
		}
		ck := chatID + "\x00" + day
		lines, hasL := dayCache[ck]
		if !hasL {
			lines = map[int]norm.Line{}
			if d, derr := kbReader.ReadDay(ctx, chatID, day); derr == nil {
				for _, m := range d.Messages {
					lines[m.N] = voice.Relabel(norm.Parse(m.N, m.Text))
				}
			}
			dayCache[ck] = lines
		}
		l, found := lines[origN]
		if !found {
			return false
		}
		return voice.Role(l, "group") != voice.RoleUser
	}

	sess.st.Lock()
	ids := make([]string, 0, len(sess.st.S.Entries))
	for id := range sess.st.S.Entries {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	rep := &historyAuditMisattributedReport{
		Command: "history-audit-misattributed",
		DryRun:  !apply,
		Applied: apply,
		Items:   []misattributedEntryItem{},
	}

	var plans []auditStripPlan
	undo := misattributedUndoManifest{
		Version:          1,
		Command:          "history-audit-misattributed",
		CreatedAt:        time.Now().UTC().Format(time.RFC3339),
		WithdrawnEntries: map[string]*entry.Entry{},
		StrippedEvidence: map[string][]entry.Evidence{},
	}

	for _, id := range ids {
		e := sess.st.S.Entries[id]
		if e == nil || e.Deleted || !e.Live() {
			continue
		}
		rep.ScannedEntries++
		if !isSelfAttributedFacet(e) {
			continue
		}
		evs := sess.st.S.EntryEvidence(e)
		if len(evs) == 0 {
			continue
		}
		flaggedSet := map[history.EvidenceCoord]bool{}
		var flaggedList []history.EvidenceCoord
		var removedRows []entry.Evidence
		for _, ev := range evs {
			if ev.Era != entry.EraHistory || ev.N <= 0 || ev.Day == "" {
				continue
			}
			chatID := chatIDFromEvidenceRef(ev.Ref)
			if chatID == "" {
				continue
			}
			if isGroupNonOwnerLine(chatID, ev.Day, ev.N) {
				c := history.CoordOf(ev)
				flaggedSet[c] = true
				flaggedList = append(flaggedList, c)
				removedRows = append(removedRows, ev)
			}
		}
		if len(flaggedList) == 0 {
			continue
		}

		// Simulate through the exact shared StripEntryEvidenceCoords core on a clone
		// so dry-run and -apply compute identical withdraw vs trim decisions.
		simClone, cerr := cloneEntryJSON(e)
		if cerr != nil {
			sess.st.Unlock()
			return nil, fmt.Errorf("clone entry %s: %w", id, cerr)
		}
		setClonedEvidence(simClone, evs)
		deleteIfEmpty := !entry.IsTrueUserOwned(simClone)
		simRes := history.StripEntryEvidenceCoords(simClone, func(ev entry.Evidence) bool {
			return ev.Era == entry.EraHistory && flaggedSet[history.CoordOf(ev)]
		}, "", deleteIfEmpty)
		if !simRes.Changed {
			continue
		}

		action := "trim_evidence"
		if simRes.DeleteEntry {
			action = "withdraw_entry"
		}
		rep.FlaggedEntries++
		rep.FlaggedEvidence += len(flaggedList)
		rep.Items = append(rep.Items, misattributedEntryItem{
			EntryID:       id,
			Facet:         string(e.Facet),
			Action:        action,
			FlaggedCoords: flaggedList,
			TotalEvidence: len(evs),
		})
		if apply {
			if simRes.DeleteEntry {
				cp, cerr := cloneEntryJSON(e)
				if cerr != nil {
					sess.st.Unlock()
					return nil, fmt.Errorf("snapshot withdrawn entry %s: %w", id, cerr)
				}
				setClonedEvidence(cp, evs)
				undo.WithdrawnEntries[id] = cp
			} else {
				undo.StrippedEvidence[id] = removedRows
			}
			plans = append(plans, auditStripPlan{
				id:           id,
				flaggedSet:   flaggedSet,
				flaggedList:  flaggedList,
				removedRows:  removedRows,
				willWithdraw: simRes.DeleteEntry,
			})
		}
	}
	sess.st.Unlock()

	if !apply {
		rep.Note = "read-only dry-run audit across hot and cold tiers; state.json was not modified (pass -apply to withdraw with an undo manifest)"
		return rep, nil
	}
	if len(plans) == 0 {
		rep.Note = "no misattributed history evidence found; state.json was not modified"
		return rep, nil
	}

	// Write & fsync the undo manifest BEFORE any entry or event write.
	undoPath, uerr := writeUndoManifestSynced(sess.hs, "misattributed-undo", undoOut, undo)
	if uerr != nil {
		return nil, fmt.Errorf("write misattributed undo manifest: %w", uerr)
	}

	now := time.Now().UTC().Format(time.RFC3339)
	var (
		evs      []entry.Event
		dirtyIDs []string
	)
	sess.st.Lock()
	for _, pl := range plans {
		e := sess.st.S.Entries[pl.id]
		if e == nil {
			continue
		}
		deleteIfEmpty := !entry.IsTrueUserOwned(e)
		sr := history.StripEntryEvidenceCoords(e, func(ev entry.Evidence) bool {
			return ev.Era == entry.EraHistory && pl.flaggedSet[history.CoordOf(ev)]
		}, "", deleteIfEmpty)
		if !sr.Changed {
			continue
		}
		if sr.DeleteEntry {
			delete(sess.st.S.Entries, pl.id)
			rep.WithdrawnEntries++
		} else {
			rep.TrimmedEntries++
		}
		dirtyIDs = append(dirtyIDs, pl.id)
		evs = append(evs, makeStripCompensatingEvent(pl.id, e, sr, "history-audit-misattributed", "strip misattributed group history evidence", now))
	}
	if len(evs) > 0 {
		if aerr := sess.st.AppendEvents(evs...); aerr != nil {
			sess.st.Unlock()
			return nil, fmt.Errorf("append audit withdrawal events: %w", aerr)
		}
	}
	sess.st.Unlock()

	if err := sess.commitAndSave(dirtyIDs); err != nil {
		return nil, fmt.Errorf("save state after misattributed withdrawal: %w", err)
	}
	rep.UndoFile = undoPath
	rep.Note = "stripped flagged misattributed history evidence across hot and cold tiers; restore with history-audit-misattributed -state <dir> -undo <undo_file>"
	return rep, nil
}

func runHistoryAuditMisattributedUndo(stateDir, undoPath string) (*historyAuditMisattributedReport, error) {
	b, err := os.ReadFile(undoPath)
	if err != nil {
		return nil, fmt.Errorf("read undo manifest: %w", err)
	}
	var undo misattributedUndoManifest
	if err := json.Unmarshal(b, &undo); err != nil {
		return nil, fmt.Errorf("decode undo manifest: %w", err)
	}

	sess, err := openOfflineHistorySession(stateDir, "history-audit-misattributed -undo", true, true)
	if err != nil {
		return nil, err
	}
	defer sess.Close()

	now := time.Now().UTC().Format(time.RFC3339)
	var (
		dirtyIDs []string
		evs      []entry.Event
		restored int
	)

	sess.st.Lock()
	// 1. Restore fully withdrawn entries if absent.
	withdrawnIDs := make([]string, 0, len(undo.WithdrawnEntries))
	for id := range undo.WithdrawnEntries {
		withdrawnIDs = append(withdrawnIDs, id)
	}
	sort.Strings(withdrawnIDs)
	for _, id := range withdrawnIDs {
		prev := undo.WithdrawnEntries[id]
		if prev == nil || sess.st.S.Entries[id] != nil {
			continue
		}
		cp, cerr := cloneEntryJSON(prev)
		if cerr != nil {
			sess.st.Unlock()
			return nil, fmt.Errorf("clone restored entry %s: %w", id, cerr)
		}
		sess.st.S.Entries[id] = cp
		restored++
		dirtyIDs = append(dirtyIDs, id)
		evs = append(evs, entry.Event{
			V:      entry.EventVersionV2,
			At:     now,
			Run:    "history-audit-misattributed-undo",
			Kind:   entry.EvObserve,
			Entry:  id,
			Detail: "restore withdrawn history entry",
			Patch:  entry.MarshalPatch(&entry.EventPatch{Entry: cp}),
		})
	}

	// 2. Delta-merge stripped evidence back onto trimmed entries without overwriting
	// subsequent user edits or daily observations.
	trimmedIDs := make([]string, 0, len(undo.StrippedEvidence))
	for id := range undo.StrippedEvidence {
		trimmedIDs = append(trimmedIDs, id)
	}
	sort.Strings(trimmedIDs)
	for _, id := range trimmedIDs {
		e := sess.st.S.Entries[id]
		if e == nil {
			continue
		}
		existing := make(map[history.EvidenceCoord]bool)
		curEv := slices.Clone(sess.st.S.EntryEvidence(e))
		for _, ev := range curEv {
			existing[history.CoordOf(ev)] = true
		}
		var added []entry.Evidence
		for _, row := range undo.StrippedEvidence[id] {
			c := history.CoordOf(row)
			if !existing[c] {
				existing[c] = true
				curEv = append(curEv, row)
				added = append(added, row)
			}
		}
		if len(added) == 0 {
			continue
		}
		setClonedEvidence(e, curEv)
		if e.Claims != nil && e.Claims.V >= 1 && e.Claims.V <= entry.ClaimsVersion {
			e.Claims.SetSeen(curEv)
		}
		for _, row := range added {
			if d := strings.TrimSpace(row.Day); d != "" {
				if e.First == "" || d < e.First {
					e.First = d
				}
			}
		}
		restored++
		dirtyIDs = append(dirtyIDs, id)
		p := &entry.EventPatch{
			KeepUpdated: true,
			Recount:     true,
			EvAdd:       added,
		}
		if e.First != "" {
			p.First = entry.StrPtr(e.First)
		}
		evs = append(evs, entry.Event{
			V:      entry.EventVersionV2,
			At:     now,
			Run:    "history-audit-misattributed-undo",
			Kind:   entry.EvObserve,
			Entry:  id,
			Detail: "restore stripped history evidence",
			Patch:  entry.MarshalPatch(p),
		})
	}
	if len(evs) > 0 {
		if aerr := sess.st.AppendEvents(evs...); aerr != nil {
			sess.st.Unlock()
			return nil, fmt.Errorf("append audit undo events: %w", aerr)
		}
	}
	sess.st.Unlock()

	if err := sess.commitAndSave(dirtyIDs); err != nil {
		return nil, fmt.Errorf("save restored state: %w", err)
	}
	return &historyAuditMisattributedReport{
		Command:         "history-audit-misattributed",
		DryRun:          false,
		Undone:          true,
		RestoredEntries: restored,
		UndoFile:        undoPath,
		Items:           []misattributedEntryItem{},
		Note:            "restored withdrawn/stripped history entries via delta merge without clobbering subsequent edits",
	}, nil
}
