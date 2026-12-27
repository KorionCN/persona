package verify

import (
	"slices"
	"testing"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/norm"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/schema"
)

func TestWindowMultiDayEvidenceDatesAndSupply(t *testing.T) {
	w := &Window{
		Chat:  "chats/synth-dm",
		Day:   "2025-03-01",
		Kind:  "dm",
		Owner: []string{"Jordan"},
		All: map[int]norm.Line{
			1: norm.Parse(1, "09:10 Alice: We should migrate AtlasDB next Monday."),
			2: norm.Parse(2, "09:15 Me: Agreed, AtlasDB migration stays on track."),
			3: norm.Parse(3, "14:00 Alice: HeliosAPI cutover is confirmed."),
			4: norm.Parse(4, "14:05 Me: Noted on HeliosAPI."),
		},
		Shown: map[int]bool{1: true, 2: true, 3: true, 4: true},
		LineDay: map[int]string{
			1: "2025-03-01",
			2: "2025-03-01",
			3: "2025-03-20",
			4: "2025-03-20",
		},
		LineOrigN: map[int]int{
			1: 1,
			2: 2,
			3: 1,
			4: 2,
		},
	}

	// Evidence from day 2 stamps day 2 while preserving composite N for downstream lookups and OrigN for projection.
	ev, rej, flags := w.Item(schema.Item{
		Claim:      "HeliosAPI cutover was confirmed on 2025-03-20.",
		When:       "2025-03-20",
		Confidence: "high",
		Evidence:   []schema.Evidence{{N: 3, Quote: "HeliosAPI cutover is confirmed", Speaker: "Alice"}},
	})
	if rej != "" {
		t.Fatalf("unexpected reject: %s", rej)
	}
	if slices.Contains(flags, DateMismatch) {
		t.Fatalf("unexpected DateMismatch for matching line day: %v", flags)
	}
	if len(ev) != 1 || ev[0].Day != "2025-03-20" || ev[0].N != 3 || w.OrigN(ev[0].N) != 1 {
		t.Fatalf("got ev=%+v origN=%d", ev, w.OrigN(ev[0].N))
	}

	// A date from day 1 cited against day 2 without day 1 mentioned in the quote must flag DateMismatch.
	_, rej, flags = w.Item(schema.Item{
		Claim:      "HeliosAPI cutover happened on 2025-03-01.",
		When:       "2025-03-01",
		Confidence: "high",
		Evidence:   []schema.Evidence{{N: 3, Quote: "HeliosAPI cutover is confirmed", Speaker: "Alice"}},
	})
	if rej != "" {
		t.Fatalf("unexpected reject: %s", rej)
	}
	if !slices.Contains(flags, DateMismatch) {
		t.Fatalf("expected DateMismatch when When points to a different day in the pack, got flags=%v", flags)
	}

	// Supply must NOT borrow AtlasDB from 2025-03-01 to satisfy a claim citing 2025-03-20 (19 days apart).
	_, srej := w.Supply("HeliosAPI depends on AtlasDB.", ev)
	if srej != DetailNotInEvidence {
		t.Fatalf("Supply crossed distant days: got %q, want %q", srej, DetailNotInEvidence)
	}

	// Supply MUST still borrow from the same day (line 3 on 2025-03-20).
	ev2, rej2, _ := w.Item(schema.Item{
		Claim:      "Noted on HeliosAPI.",
		Confidence: "high",
		Evidence:   []schema.Evidence{{N: 4, Quote: "Noted on HeliosAPI", Speaker: "Me"}},
	})
	if rej2 != "" {
		t.Fatalf("unexpected reject: %s", rej2)
	}
	supplied, srej2 := w.Supply("HeliosAPI cutover confirmed, noted.", ev2)
	if srej2 != "" {
		t.Fatalf("Supply same-day failed: %s", srej2)
	}
	if len(supplied) < 1 || supplied[0].Day != "2025-03-20" {
		t.Fatalf("unexpected supplied evidence: %+v", supplied)
	}
}

// TestWindowSupplyRejectsNonAdjacentDaysAndAllowsAdjacentDay specifically pins
// the 1-day adjacency boundary in verify.Supply (M7): a detail on an adjacent
// day (+1d) may be borrowed, while a detail two days away (+2d) must be rejected.
func TestWindowSupplyRejectsNonAdjacentDaysAndAllowsAdjacentDay(t *testing.T) {
	w := &Window{
		Chat: "chats/synth-dm",
		Day:  "2025-04-01",
		Kind: "dm",
		All: map[int]norm.Line{
			1: norm.Parse(1, "09:00 Me: Planning the ZephyrGrid migration schedule."),
			2: norm.Parse(2, "09:10 Alice: Confirmed NimbusProxy rollout for morning."),
			3: norm.Parse(3, "09:20 Alice: Finalized CobaltRelay cutover plan."),
		},
		Shown: map[int]bool{1: true, 2: true, 3: true},
		LineDay: map[int]string{
			1: "2025-04-01",
			2: "2025-04-02", // adjacent (+1 day)
			3: "2025-04-03", // non-adjacent (+2 days)
		},
	}
	ev, rej, _ := w.Item(schema.Item{
		Claim:      "Planning the ZephyrGrid migration schedule.",
		Confidence: "high",
		Evidence:   []schema.Evidence{{N: 1, Quote: "Planning the ZephyrGrid migration schedule", Speaker: "Me"}},
	})
	if rej != "" {
		t.Fatalf("unexpected reject: %s", rej)
	}
	if _, srej := w.Supply("ZephyrGrid migration schedule: NimbusProxy", ev); srej != "" {
		t.Fatalf("adjacent day (+1d) Supply must succeed, got %q", srej)
	}
	if _, srej := w.Supply("ZephyrGrid migration schedule: CobaltRelay", ev); srej != DetailNotInEvidence {
		t.Fatalf("M7: non-adjacent day (+2d) Supply must return %q, got %q", DetailNotInEvidence, srej)
	}
}
