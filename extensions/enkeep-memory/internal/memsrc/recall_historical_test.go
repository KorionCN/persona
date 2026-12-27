package memsrc

import (
	"strings"
	"testing"
	"time"
)

// TestHistoricalRecallPrefixAppliedAfterDedupAndTruncation verifies that
// historical World facts from the same date are NOT falsely deduplicated by the
// shared "[Historical record YYYY-MM-DD (past context, not current state)] "
// prefix, and that the prefix does not eat into the 220-byte body ceiling.
func TestHistoricalRecallPrefixAppliedAfterDedupAndTruncation(t *testing.T) {
	opts := DefaultRecallIndexOptions()
	opts.NowDay = "2026-12-26"
	wantPrefix := "[Historical record 2021-05-10 (past context, not current state)] "

	t.Run("two_unrelated_short_facts_same_day_not_deduped", func(t *testing.T) {
		idx := BuildRecallIndex([]RecallSource{
			{
				ID:            "hist-short-1",
				Facet:         "world",
				Domain:        "life",
				Text:          "Moved to Austin",
				HistoricalDay: "2021-05-10",
				UpdatedAt:     "2021-05-10",
				LastDay:       "2021-05-10",
				SourceRef:     "chats/dm-1",
				SpeakerUser:   true,
				Confirmed:     true,
			},
			{
				ID:            "hist-short-2",
				Facet:         "world",
				Domain:        "life",
				Text:          "Joined Beta Lab",
				HistoricalDay: "2021-05-10",
				UpdatedAt:     "2021-05-10",
				LastDay:       "2021-05-10",
				SourceRef:     "chats/dm-2",
				SpeakerUser:   true,
				Confirmed:     true,
			},
		}, opts)

		res := SelectRecall(RecallRequest{
			Trigger:             RecallTriggerTurnOpen,
			Domain:              "life",
			IsOwnerPrivateSpace: true,
			Query:               "Austin Beta Lab",
			Kinds:               []string{RecallKindEntityFact},
			MaxBytes:            1200,
		}, idx, nil, time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC))
		if len(res.Items) != 2 {
			t.Fatalf("both short historical facts must survive dedup, got %d: %+v", len(res.Items), res.Items)
		}
		for _, it := range res.Items {
			if !strings.HasPrefix(it.Text, wantPrefix) {
				t.Fatalf("item %s missing historical output prefix: %q", it.ID, it.Text)
			}
		}
	})

	t.Run("prefix_does_not_shrink_body_truncation_budget", func(t *testing.T) {
		longBody := "Completed the north cedar greenhouse rainwater cistern installation and calibrated all four pressure-regulated drip manifolds for seasonal bench watering across beds one through four."
		if len(longBody) < 160 || len(longBody) > RecallMaxItemTextBytes {
			t.Fatalf("test setup: longBody len=%d should be in [160, %d]", len(longBody), RecallMaxItemTextBytes)
		}
		idx := BuildRecallIndex([]RecallSource{
			{
				ID:            "hist-long-3",
				Facet:         "world",
				Domain:        "life",
				Text:          longBody,
				HistoricalDay: "2021-05-10",
				UpdatedAt:     "2021-05-10",
				LastDay:       "2021-05-10",
				SourceRef:     "chats/dm-3",
				SpeakerUser:   true,
				Confirmed:     true,
			},
		}, opts)

		res := SelectRecall(RecallRequest{
			Trigger:             RecallTriggerTurnOpen,
			Domain:              "life",
			IsOwnerPrivateSpace: true,
			Query:               "cedar greenhouse cistern manifolds",
			Kinds:               []string{RecallKindEntityFact},
			MaxBytes:            1200,
		}, idx, nil, time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC))
		if len(res.Items) != 1 {
			t.Fatalf("expected 1 item, got %d", len(res.Items))
		}
		if !strings.HasPrefix(res.Items[0].Text, wantPrefix) {
			t.Fatalf("missing historical prefix: %q", res.Items[0].Text)
		}
		if got := strings.TrimPrefix(res.Items[0].Text, wantPrefix); got != longBody {
			t.Fatalf("historical prefix truncated body text:\ngot:  %q\nwant: %q", got, longBody)
		}
	})

	// Fix 1 + N3: current live entry wins over historical duplicate without inheriting
	// HistoricalDay; missing date emits unknown-date prefix; miss_retry expansion,
	// tool_error (strict <=256B ceiling), and non-World facets (workflow/tool/rule)
	// all go through the single formatter and obey MaxBytes strictly.
	t.Run("current_wins_over_historical_and_no_prefix_leak", func(t *testing.T) {
		idx := BuildRecallIndex([]RecallSource{
			{
				ID:            "hist-dup",
				Facet:         "world",
				Domain:        "work",
				Text:          "Deployment scripts run from the release container image on host alpha",
				LineageKey:    "lin-deploy-1",
				HistoricalDay: "2021-05-10",
				UpdatedAt:     "2021-05-10",
				LastDay:       "2021-05-10",
				SourceRef:     "chats/dm-1",
				SpeakerUser:   true,
				Confirmed:     true,
			},
			{
				ID:          "live-dup",
				Facet:       "world",
				Domain:      "work",
				Text:        "Deployment scripts run from the release container image on host alpha",
				LineageKey:  "lin-deploy-1",
				UpdatedAt:   "2026-12-20",
				LastDay:     "2026-12-20",
				SourceRef:   "chats/dm-2",
				SpeakerUser: true,
				Confirmed:   true,
			},
		}, opts)
		res := SelectRecall(RecallRequest{
			Trigger:  RecallTriggerTurnOpen,
			Domain:   "work",
			Query:    "Deployment scripts release container image host alpha",
			Kinds:    []string{RecallKindEntityFact},
			MaxBytes: 1200,
		}, idx, nil, time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC))
		if len(res.Items) != 1 {
			t.Fatalf("expected 1 deduplicated item, got %d: %+v", len(res.Items), res.Items)
		}
		if res.Items[0].ID != "live-dup" {
			t.Fatalf("current live entry must beat historical duplicate in index dedup, got %s", res.Items[0].ID)
		}
		if strings.Contains(res.Items[0].Text, "[Historical record") || res.Items[0].HistoricalDay != "" {
			t.Fatalf("live winner must not carry historical marker: %+v", res.Items[0])
		}

		// Also verify engine-level dedupRecallItems (historical in hot index vs live in extras).
		histOnlyIdx := BuildRecallIndex([]RecallSource{
			{
				ID:            "hist-engine-dup",
				Facet:         "world",
				Domain:        "work",
				Text:          "Backup snapshots run nightly from the archive worker pool on node beta",
				LineageKey:    "lin-backup-1",
				HistoricalDay: "2021-05-10",
				UpdatedAt:     "2021-05-10",
				LastDay:       "2021-05-10",
				SourceRef:     "chats/dm-1",
				SpeakerUser:   true,
				Confirmed:     true,
			},
		}, opts)
		liveExtra := RecallItem{
			ID:         "live-engine-dup",
			Kind:       RecallKindEntityFact,
			Domain:     "work",
			Text:       "Backup snapshots run nightly from the archive worker pool on node beta",
			LineageKey: "lin-backup-1",
			SourceRef:  "chats/dm-2",
			UpdatedAt:  "2026-12-20",
			Verified:   true,
			Rank:       720,
		}
		res2 := SelectRecallWithStats(RecallRequest{
			Trigger:  RecallTriggerTurnOpen,
			Domain:   "work",
			Query:    "Backup snapshots archive worker pool node beta",
			Kinds:    []string{RecallKindEntityFact},
			MaxBytes: 1200,
		}, histOnlyIdx, []RecallItem{liveExtra}, nil, nil, time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC))
		if len(res2.Items) != 1 || res2.Items[0].ID != "live-engine-dup" {
			t.Fatalf("engine dedup: live extra must beat historical index item, got %+v", res2.Items)
		}
		if strings.Contains(res2.Items[0].Text, "[Historical record") || res2.Items[0].HistoricalDay != "" {
			t.Fatalf("engine dedup: live winner must not inherit HistoricalDay: %+v", res2.Items[0])
		}
	})

	t.Run("unknown_date_emits_explicit_prefix_and_budget_is_never_exceeded", func(t *testing.T) {
		// Raw body is 90B (fits in 128B floor without prefix), while unknown-date prefix (68B)
		// brings delivered size to 158B (> 128B). Prefix-aware budget arbitration must reject it.
		idx := BuildRecallIndex([]RecallSource{
			{
				ID:            "hist-unknown-date",
				Facet:         "world",
				Domain:        "life",
				Text:          "Kept seasonal heirloom seed jars inside the cedar north cellar cabinet beside the labels",
				HistoricalDay: HistoricalDayUnknown,
				SourceRef:     "chats/dm-4",
				SpeakerUser:   true,
				Confirmed:     true,
			},
		}, opts)
		tooTight := SelectRecall(RecallRequest{
			Trigger:             RecallTriggerTurnOpen,
			Domain:              "life",
			IsOwnerPrivateSpace: true,
			Query:               "seasonal heirloom seed jars cedar north cellar cabinet",
			Kinds:               []string{RecallKindEntityFact},
			MaxBytes:            128,
		}, idx, nil, time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC))
		if len(tooTight.Items) != 0 || tooTight.TotalBytes > 128 {
			t.Fatalf("prefix-aware budget must reject 158B formatted item under 128B cap: items=%d TotalBytes=%d", len(tooTight.Items), tooTight.TotalBytes)
		}

		okRes := SelectRecall(RecallRequest{
			Trigger:             RecallTriggerTurnOpen,
			Domain:              "life",
			IsOwnerPrivateSpace: true,
			Query:               "seasonal heirloom seed jars cedar north cellar cabinet",
			Kinds:               []string{RecallKindEntityFact},
			MaxBytes:            400,
		}, idx, nil, time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC))
		if len(okRes.Items) != 1 {
			t.Fatalf("expected 1 item, got %d", len(okRes.Items))
		}
		wantUnknown := "[Historical record (date unknown, past context, not current state)] "
		if !strings.HasPrefix(okRes.Items[0].Text, wantUnknown) {
			t.Fatalf("unknown-date historical item must carry explicit unknown-date prefix: %q", okRes.Items[0].Text)
		}
		if okRes.TotalBytes > 400 || okRes.TotalBytes != RenderRecallItemBytes(okRes.Items[0]) {
			t.Fatalf("budget accounting mismatch: TotalBytes=%d render=%d", okRes.TotalBytes, RenderRecallItemBytes(okRes.Items[0]))
		}
	})

	// N3: miss_retry explicit expansion + tool_error + non-World (workflow/tool_pitfall) historical prefix & <=256B ceiling.
	t.Run("miss_retry_expansion_and_tool_error_and_non_world_facets", func(t *testing.T) {
		idx := BuildRecallIndex([]RecallSource{
			{
				ID:            "hist-wf-1",
				Facet:         "pattern",
				MemoryClass:   "workflow_policy",
				Domain:        "work",
				TaskType:      "solution_design",
				TaskHint:      "release checklist",
				Steps:         []string{"Run unit checks", "Tag build"},
				Text:          "Run unit checks then tag build",
				HistoricalDay: "2021-05-10",
				UpdatedAt:     "2021-05-10",
				LastDay:       "2021-05-10",
				SourceRef:     "chats/dm-wf",
				SpeakerUser:   true,
				Confirmed:     true,
			},
			{
				ID:            "hist-tool-1",
				Facet:         "pattern",
				MemoryClass:   "env_procedure",
				Domain:        "work",
				ToolScope:     "cli:git",
				Pitfall:       "Running git clean with -fdx removes untracked local fixture archives in sandbox builds",
				Fix:           "Run git status and inspect untracked directories before cleaning the workspace tree",
				ErrorSigs:     []string{"untracked_fixture_lost"},
				HistoricalDay: "2026-12-10",
				UpdatedAt:     "2026-12-10",
				LastDay:       "2026-12-10",
				SourceRef:     "chats/dm-tool",
				SpeakerUser:   true,
				UserCorrected: true,
				Sessions:      2,
				Count:         3,
			},
		}, opts)

		expRes := SelectRecall(RecallRequest{
			Trigger:  RecallTriggerMissRetry,
			Domain:   "work",
			ItemIDs:  []string{"hist-wf-1"},
			MaxBytes: 600,
		}, idx, nil, time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC))
		if len(expRes.Items) != 1 || !strings.HasPrefix(expRes.Items[0].Text, wantPrefix) {
			t.Fatalf("N3: miss_retry expansion must attach historical prefix to non-World workflow card: %+v", expRes.Items)
		}
		if expRes.TotalBytes > 600 {
			t.Fatalf("miss_retry TotalBytes %d exceeded cap 600", expRes.TotalBytes)
		}

		errRes := SelectRecall(RecallRequest{
			Trigger:    RecallTriggerToolError,
			Domain:     "work",
			ToolScopes: []string{"cli:git"},
			ErrorSig:   "untracked_fixture_lost",
		}, idx, nil, time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC))
		if len(errRes.Items) != 1 {
			t.Fatalf("expected 1 tool_error item, got %d", len(errRes.Items))
		}
		wantToolPrefix := "[Historical record 2026-12-10 (past context, not current state)] "
		if !strings.HasPrefix(errRes.Items[0].Text, wantToolPrefix) {
			t.Fatalf("N3: tool_error must attach historical prefix: %q", errRes.Items[0].Text)
		}
		if errRes.TotalBytes > RecallToolErrorItemMaxBytes {
			t.Fatalf("tool_error TotalBytes %d exceeded hard 256B ceiling: %+v", errRes.TotalBytes, errRes.Items[0])
		}
	})
}
