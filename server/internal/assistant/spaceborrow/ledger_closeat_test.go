package spaceborrow

import (
	"testing"

	"github.com/nwverse/persona/server/internal/proto"
	"pgregory.net/rapid"
)

func TestCloseAtNarrowsBorrowEndWhenEarlierOwnerTurnObservedLater(t *testing.T) {
	session := "main-closeat-narrow"
	book.add(record{id: "b1", session: session, machine: "mac", space: "health", start: 10})

	// Simulate KBWrite observing a later turn (seq 20) via lastTurn(turns=1) before
	// history scanning sees the intervening owner turn (seq 15).
	book.closeAt(session, 20)

	// History scan observes the intervening owner turn (seq 15).
	pageWithTurn15 := []proto.Item{
		{Seq: 15, Role: "user", Kind: proto.KindText, Text: "normal unrelated question"},
		{Seq: 16, Role: "assistant", Kind: proto.KindText, Text: "normal unrelated answer"},
	}
	got1 := Without(session, pageWithTurn15)
	if len(got1) != 2 {
		t.Fatalf("page with turn 15 filtered unexpectedly: got %d items, want 2", len(got1))
	}

	// A subsequent page starting mid-turn inside turn 15 (seq 16) must NOT be stripped as part
	// of the borrowed turn 10.
	midTurn15 := []proto.Item{
		{Seq: 16, Role: "assistant", Kind: proto.KindText, Text: "normal unrelated answer"},
	}
	got2 := Without(session, midTurn15)
	if len(got2) != 1 || got2[0].Seq != 16 {
		t.Fatalf("mid-turn page of turn 15 was falsely stripped by stale borrow end=20: got %+v", got2)
	}

	// A mid-turn page still inside the borrowed turn 10 (seq 12) must still be stripped.
	midTurn10 := []proto.Item{
		{Seq: 12, Role: "assistant", Kind: proto.KindText, Text: "reply summarizing borrowed data"},
	}
	if got3 := Without(session, midTurn10); len(got3) != 0 {
		t.Fatalf("mid-turn page inside borrowed turn 10 leaked: got %+v", got3)
	}
}

func TestLedgerCloseAtOrderIndependenceProperty(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		var l ledger
		l.m = map[string][]record{}
		start := rapid.IntRange(1, 50).Draw(rt, "start")
		l.add(record{id: "b", session: "s", start: start})

		n := rapid.IntRange(1, 12).Draw(rt, "n")
		seqs := make([]int, n)
		wantEnd := 0
		for i := range seqs {
			seq := rapid.IntRange(1, 120).Draw(rt, "seq")
			seqs[i] = seq
			if seq > start && (wantEnd == 0 || seq < wantEnd) {
				wantEnd = seq
			}
		}

		for _, seq := range seqs {
			l.closeAt("s", seq)
		}
		recs := l.records("s")
		if len(recs) != 1 {
			rt.Fatalf("records len = %d, want 1", len(recs))
		}
		if recs[0].end != wantEnd {
			rt.Fatalf("start=%d seqs=%v: got end=%d, want earliest seq>start (%d)", start, seqs, recs[0].end, wantEnd)
		}
		_, isOpen := l.open("s")
		if isOpen != (wantEnd == 0) {
			rt.Fatalf("open()=%v, want %v (end=%d)", isOpen, wantEnd == 0, wantEnd)
		}
	})
}
