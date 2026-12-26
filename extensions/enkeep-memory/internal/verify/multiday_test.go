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
