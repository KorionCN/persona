package main

// Repeatable History Lane operational commands:
//   - history-clean-queue: dry-run by default; scans pending history queue items and
//     skips missing-day items (clearing dayfp so reappearance re-enqueues once) and
//     structurally excluded items (bot chats, zero-owner groups, short fragments).
//   - history-reset-watermark: dry-run by default; clears selected source/chat entries
//     in history/watermark.json so the next discovery pass rescans them cleanly.
//   - history-audit-misattributed: dry-run read-only listing by default; detects
//     already-ingested history entries citing non-owner speakers in group chats using
//     original (Day, N) evidence coordinates, and supports reversible withdrawal
//     (-apply with pre-write undo manifest) plus one-step restoration (-undo).

import (
	"context"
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

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/history"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/kbsrc"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/norm"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/store"
)

func resolveOfflineKBDir(stateDir, kbDir string) string {
	if s := strings.TrimSpace(kbDir); s != "" {
		return s
	}
	candidate := filepath.Join(strings.TrimSpace(stateDir), "kb")
	if info, err := os.Stat(candidate); err == nil && info.IsDir() {
		return candidate
	}
	return ""
}

func resolveOfflineOwnerNames(ctx context.Context, fx *kbsrc.Fixture, extraCSV string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			return
		}
		seen[s] = true
		out = append(out, s)
	}
	if fx != nil {
		if own, err := fx.Owner(ctx); err == nil {
			add(own.Name)
			for _, a := range own.Aliases {
				add(a)
			}
			for _, h := range own.Handles {
				add(h.Value)
			}
		}
	}
	for _, part := range strings.Split(extraCSV, ",") {
		add(part)
	}
	return out
}

func isOfflineOwnerSpeaker(speaker string, owners []string) bool {
	s := strings.TrimSpace(speaker)
	if s == "" {
		return false
	}
	if s == norm.Me || strings.EqualFold(s, "me") || s == "我自己" { // i18n-ignore: exact KB self-speaker label
		return true
	}
	q := norm.Q(s)
	if q == "" {
		return false
	}
	for _, o := range owners {
		if oq := norm.Q(o); oq != "" && oq == q {
			return true
		}
	}
	return false
}

// --- 1. history-clean-queue ---

type historyCleanQueueReport struct {
	Command           string `json:"command"`
	DryRun            bool   `json:"dry_run"`
	Applied           bool   `json:"applied,omitempty"`
	PendingScanned    int    `json:"pending_scanned"`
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
	owners := fs.String("owner", "", "comma-separated owner display names in addition to kb/owner.json")
	apply := fs.Bool("apply", false, "skip matched pending queue items (default is dry-run)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*stateDir) == "" {
		return fmt.Errorf("-state is required (the extension data directory)")
	}
	rep, err := runHistoryCleanQueue(*stateDir, *kbDir, *owners, *apply)
	if err != nil {
		return err
	}
	return printHistoryJSON(rep)
}

func runHistoryCleanQueue(stateDir, kbDir, ownerCSV string, apply bool) (*historyCleanQueueReport, error) {
	dir := strings.TrimSpace(stateDir)
	hs, err := history.Open(dir)
	if err != nil {
		return nil, fmt.Errorf("open history sidecar: %w", err)
	}
	effKB := resolveOfflineKBDir(dir, kbDir)
	if effKB == "" {
		return nil, fmt.Errorf("-kb is required (or <state>/kb must exist)")
	}
	fx, err := kbsrc.LoadFixture(effKB)
	if err != nil {
		return nil, fmt.Errorf("load kb dir %s: %w", effKB, err)
	}
	ctx := context.Background()
	kbReader := history.NewKBSourceAdapter(fx)
	admCfg := history.StructuralAdmissionConfig{
		OwnerNames: resolveOfflineOwnerNames(ctx, fx, ownerCSV),
	}

	q := hs.TypedQueue()
	pending, err := q.Pending()
	if err != nil {
		return nil, fmt.Errorf("load pending queue: %w", err)
	}
	fpCache := history.NewDayFPCache(hs)
	kindCache := map[string]string{}
	now := time.Now().UTC()

	rep := &historyCleanQueueReport{
		Command: "history-clean-queue",
		DryRun:  !apply,
		Applied: apply,
	}
	for _, it := range pending {
		if it.Era != history.EraHistory {
			continue
		}
		rep.PendingScanned++
		day, derr := kbReader.ReadDay(ctx, it.Chat, it.Day)
		if derr != nil {
			if errors.Is(derr, history.ErrDayNotFound) {
				rep.MatchedMissingDay++
				if apply {
					if serr := q.Skip(it, history.SkipReasonDayNotFound); serr != nil {
						return nil, fmt.Errorf("skip missing day %s/%s: %w", it.Chat, it.Day, serr)
					}
					if cerr := fpCache.Clear(it.Chat, it.Day, now); cerr != nil {
						return nil, fmt.Errorf("clear dayfp %s/%s: %w", it.Chat, it.Day, cerr)
					}
					rep.Skipped++
					rep.DayFPCleared++
				}
				continue
			}
			return nil, fmt.Errorf("read day %s/%s: %w", it.Chat, it.Day, derr)
		}
		kind, ok := kindCache[it.Chat]
		if !ok {
			if meta, merr := kbReader.GetChatMeta(ctx, it.Chat); merr == nil {
				kind = meta.Kind
			}
			kindCache[it.Chat] = kind
		}
		admit, reason := history.AdmitDayStructural(kind, day, admCfg)
		if admit {
			continue
		}
		switch reason {
		case "structural:bot_chat":
			rep.MatchedBot++
		case "structural:group_no_owner_speech":
			rep.MatchedGroupNoOwn++
		default:
			rep.MatchedShort++
		}
		if apply {
			if serr := q.Skip(it, reason); serr != nil {
				return nil, fmt.Errorf("skip item %s/%s: %w", it.Chat, it.Day, serr)
			}
			rep.Skipped++
		}
	}
	if apply {
		rep.Note = "applied queue cleanup; missing-day skips cleared dayfp so reappearing days will re-enqueue once"
	} else {
		rep.Note = "dry-run only; queue.jsonl was not modified (pass -apply to execute)"
	}
	return rep, nil
}

// --- 2. history-reset-watermark ---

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
	dir := strings.TrimSpace(stateDir)
	hs, err := history.Open(dir)
	if err != nil {
		return nil, fmt.Errorf("open history sidecar: %w", err)
	}
	wms, err := hs.Watermarks().Load()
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
		if err := hs.Watermarks().Save(remaining); err != nil {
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

// --- 3. history-audit-misattributed (Override 3: read-only listing + reversible withdraw, default dry-run) ---

type misattributedCoord struct {
	Day string `json:"day"`
	N   int    `json:"n"`
}

type misattributedEntryItem struct {
	EntryID       string               `json:"entry_id"`
	Facet         string               `json:"facet"`
	Action        string               `json:"action"` // withdraw_entry | trim_evidence
	FlaggedCoords []misattributedCoord `json:"flagged_coords"`
	TotalEvidence int                  `json:"total_evidence"`
}

type misattributedUndoRecord struct {
	Command         string                  `json:"command"`
	CreatedAt       string                  `json:"created_at"`
	WithdrawnIDs    []string                `json:"withdrawn_ids,omitempty"`
	TrimmedIDs      []string                `json:"trimmed_ids,omitempty"`
	PreviousEntries map[string]*entry.Entry `json:"previous_entries,omitempty"`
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
	owners := fs.String("owner", "", "comma-separated owner display names in addition to kb/owner.json")
	apply := fs.Bool("apply", false, "withdraw flagged misattributed entries with a pre-write undo manifest (default is read-only dry-run)")
	undoFile := fs.String("undo", "", "restore entries previously withdrawn by history-audit-misattributed -apply")
	undoOut := fs.String("undo-out", "", "path to write the pre-write undo manifest when -apply is set")
	if err := fs.Parse(args); err != nil {
		return err
	}
	dir := strings.TrimSpace(*stateDir)
	if dir == "" {
		return fmt.Errorf("-state is required (the extension data directory)")
	}
	if strings.TrimSpace(*undoFile) != "" {
		if *apply {
			return fmt.Errorf("-undo and -apply are mutually exclusive")
		}
		rep, err := runHistoryAuditMisattributedUndo(dir, strings.TrimSpace(*undoFile))
		if err != nil {
			return err
		}
		return printHistoryJSON(rep)
	}
	rep, err := runHistoryAuditMisattributed(dir, strings.TrimSpace(*kbDir), strings.TrimSpace(*owners), *apply, strings.TrimSpace(*undoOut))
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
	case entry.Persona, entry.Interaction, entry.Judgement, entry.Workflow:
		return true
	default:
		return false
	}
}

func chatIDFromEvidenceRef(ref string) string {
	r := strings.TrimSpace(ref)
	if strings.HasPrefix(r, "chats/") {
		return strings.TrimPrefix(r, "chats/")
	}
	return ""
}

func runHistoryAuditMisattributed(stateDir, kbDir, ownerCSV string, apply bool, undoOut string) (*historyAuditMisattributedReport, error) {
	dir := strings.TrimSpace(stateDir)
	st, err := store.Open(dir)
	if err != nil {
		return nil, fmt.Errorf("open state: %w", err)
	}
	if apply {
		if err := checkOfflineMutationGuards(st, "history-audit-misattributed -apply"); err != nil {
			return nil, err
		}
	}
	effKB := resolveOfflineKBDir(dir, kbDir)
	if effKB == "" {
		return nil, fmt.Errorf("-kb is required (or <state>/kb must exist)")
	}
	fx, err := kbsrc.LoadFixture(effKB)
	if err != nil {
		return nil, fmt.Errorf("load kb dir %s: %w", effKB, err)
	}
	ctx := context.Background()
	kbReader := history.NewKBSourceAdapter(fx)
	ownerNames := resolveOfflineOwnerNames(ctx, fx, ownerCSV)

	kindCache := map[string]string{}
	dayCache := map[string]map[int]string{} // chat+"\x00"+day -> origN -> speaker

	speakerFor := func(chatID, day string, origN int) (kind, speaker string, ok bool) {
		k, hasK := kindCache[chatID]
		if !hasK {
			if meta, merr := kbReader.GetChatMeta(ctx, chatID); merr == nil {
				k = meta.Kind
			}
			kindCache[chatID] = k
		}
		if !strings.EqualFold(strings.TrimSpace(k), "group") {
			return k, "", false
		}
		ck := chatID + "\x00" + day
		lines, hasL := dayCache[ck]
		if !hasL {
			lines = map[int]string{}
			if d, derr := kbReader.ReadDay(ctx, chatID, day); derr == nil {
				for _, m := range d.Messages {
					l := norm.Parse(m.N, m.Text)
					lines[m.N] = l.Speaker
				}
			}
			dayCache[ck] = lines
		}
		sp, found := lines[origN]
		return k, sp, found
	}

	ids := make([]string, 0, len(st.S.Entries))
	for id := range st.S.Entries {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	rep := &historyAuditMisattributedReport{
		Command: "history-audit-misattributed",
		DryRun:  !apply,
		Applied: apply,
		Items:   []misattributedEntryItem{},
	}

	undo := misattributedUndoRecord{
		Command:         "history-audit-misattributed",
		CreatedAt:       time.Now().UTC().Format(time.RFC3339),
		PreviousEntries: map[string]*entry.Entry{},
	}

	type mutation struct {
		id       string
		withdraw bool
		keptEv   []entry.Evidence
	}
	var mutations []mutation

	for _, id := range ids {
		e := st.S.Entries[id]
		if e == nil || e.Deleted || !e.Live() {
			continue
		}
		rep.ScannedEntries++
		if !isSelfAttributedFacet(e) {
			continue
		}
		evs := st.S.EntryEvidence(e)
		if len(evs) == 0 {
			continue
		}
		var flagged []misattributedCoord
		var kept []entry.Evidence
		for _, ev := range evs {
			isBad := false
			if ev.Era == entry.EraHistory && ev.N > 0 && ev.Day != "" {
				if chatID := chatIDFromEvidenceRef(ev.Ref); chatID != "" {
					if _, sp, found := speakerFor(chatID, ev.Day, ev.N); found && !isOfflineOwnerSpeaker(sp, ownerNames) {
						isBad = true
					}
				}
			}
			if isBad {
				flagged = append(flagged, misattributedCoord{Day: ev.Day, N: ev.N})
			} else {
				kept = append(kept, ev)
			}
		}
		if len(flagged) == 0 {
			continue
		}
		rep.FlaggedEntries++
		rep.FlaggedEvidence += len(flagged)
		action := "trim_evidence"
		withdraw := len(kept) == 0
		if withdraw {
			action = "withdraw_entry"
		}
		rep.Items = append(rep.Items, misattributedEntryItem{
			EntryID:       id,
			Facet:         string(e.Facet),
			Action:        action,
			FlaggedCoords: flagged,
			TotalEvidence: len(evs),
		})
		if apply {
			cp, cerr := cloneEntryJSON(e)
			if cerr != nil {
				return nil, fmt.Errorf("snapshot entry %s: %w", id, cerr)
			}
			undo.PreviousEntries[id] = cp
			if withdraw {
				undo.WithdrawnIDs = append(undo.WithdrawnIDs, id)
			} else {
				undo.TrimmedIDs = append(undo.TrimmedIDs, id)
			}
			mutations = append(mutations, mutation{id: id, withdraw: withdraw, keptEv: kept})
		}
	}

	if !apply {
		rep.Note = "read-only dry-run audit; state.json was not modified (pass -apply to withdraw with an undo manifest)"
		return rep, nil
	}

	if len(mutations) == 0 {
		rep.Note = "no misattributed entries found; state.json was not modified"
		return rep, nil
	}

	hs, herr := history.Open(dir)
	if herr != nil {
		return nil, fmt.Errorf("open history sidecar: %w", herr)
	}
	undoPath := strings.TrimSpace(undoOut)
	if undoPath == "" {
		stamp := time.Now().UTC().Format("20060102T150405Z")
		undoPath = hs.Path("misattributed-undo-" + stamp + ".json")
	}
	if err := writeJSONFileAtomic(undoPath, undo); err != nil {
		return nil, fmt.Errorf("write misattributed undo file %s: %w", undoPath, err)
	}

	dirty := make([]string, 0, len(mutations))
	st.Lock()
	for _, m := range mutations {
		dirty = append(dirty, m.id)
		if m.withdraw {
			delete(st.S.Entries, m.id)
			rep.WithdrawnEntries++
		} else if e := st.S.Entries[m.id]; e != nil {
			replaceEntryEvidenceOffline(e, m.keptEv)
			rep.TrimmedEntries++
		}
	}
	slices.Sort(dirty)
	st.MarkColdDirty(dirty...)
	st.Unlock()

	if err := st.Save(); err != nil {
		return nil, fmt.Errorf("save state after withdrawal: %w", err)
	}
	rep.UndoFile = undoPath
	rep.Note = "withdrew flagged misattributed history entries; restore with history-audit-misattributed -state <dir> -undo <undo_file>"
	return rep, nil
}

func replaceEntryEvidenceOffline(e *entry.Entry, evs []entry.Evidence) {
	e.Evidence = evs
}

func runHistoryAuditMisattributedUndo(stateDir, undoPath string) (*historyAuditMisattributedReport, error) {
	dir := strings.TrimSpace(stateDir)
	b, err := os.ReadFile(undoPath)
	if err != nil {
		return nil, fmt.Errorf("read undo file: %w", err)
	}
	var undo misattributedUndoRecord
	if err := json.Unmarshal(b, &undo); err != nil {
		return nil, fmt.Errorf("decode undo file: %w", err)
	}
	st, err := store.Open(dir)
	if err != nil {
		return nil, fmt.Errorf("open state: %w", err)
	}
	if err := checkOfflineMutationGuards(st, "history-audit-misattributed -undo"); err != nil {
		return nil, err
	}

	dirty := make([]string, 0, len(undo.PreviousEntries))
	restored := 0
	st.Lock()
	for id, prev := range undo.PreviousEntries {
		cp, cerr := cloneEntryJSON(prev)
		if cerr != nil {
			st.Unlock()
			return nil, fmt.Errorf("clone entry %s: %w", id, cerr)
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
	return &historyAuditMisattributedReport{
		Command:         "history-audit-misattributed",
		DryRun:          false,
		Undone:          true,
		RestoredEntries: restored,
		UndoFile:        undoPath,
		Items:           []misattributedEntryItem{},
		Note:            "restored withdrawn/trimmed entries from undo manifest",
	}, nil
}
