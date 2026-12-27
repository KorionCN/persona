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
}
