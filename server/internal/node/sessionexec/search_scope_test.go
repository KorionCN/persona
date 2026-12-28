package sessionexec

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/devicewire"
)

// A search scoped to one session reads only that session, however many newer ones also match, and asks for the
// larger hit cap search in chat lists.
func TestScanScopedToOneSession(t *testing.T) {
	now := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)
	src := &rapidSearchSource{
		cands: []SearchCandidate{
			{ID: "newer", Harness: "claude", Mtime: now},
			{ID: "wanted", Harness: "claude", Mtime: now.Add(-time.Hour)},
			{ID: "older", Harness: "codex", Mtime: now.Add(-2 * time.Hour)},
		},
		hitByID: map[string]int{"newer": 10, "wanted": 10, "older": 10},
	}
	p := devicewire.SessionsSearchParams{Query: "w", SessionID: "wanted"}
	reply := Scan(context.Background(), src, []string{"w"}, p, 1)
	if len(reply.Sessions) != 1 || reply.Sessions[0].SessionID != "wanted" {
		t.Fatalf("scoped scan answered %+v, want only the session asked for", reply.Sessions)
	}
	if !reply.Scoped || len(reply.Uncovered) != 0 {
		t.Fatalf("scoped scan: scoped=%v uncovered=%v", reply.Scoped, reply.Uncovered)
	}
	if got := MaxHitsFor(p); got != searchMaxHitsScoped {
		t.Fatalf("scoped hit cap = %d, want %d", got, searchMaxHitsScoped)
	}
	if got := MaxHitsFor(devicewire.SessionsSearchParams{Query: "w"}); got != SearchMaxHitsPerSession {
		t.Fatalf("cross-session hit cap = %d, want %d", got, SearchMaxHitsPerSession)
	}
	if none := Scan(context.Background(), src, []string{"w"}, devicewire.SessionsSearchParams{Query: "w", SessionID: "absent"}, 5); len(none.Sessions) != 0 || none.Uncovered["session"] != 1 {
		t.Fatalf("a session this node does not have answered %+v", none.Sessions)
	}
}

// bigHitSource answers its one session with hits whose snippets together pass the answer's size cap.
type bigHitSource struct{ rapidSearchSource }

func (s *bigHitSource) Hits(context.Context, SearchCandidate, []string, bool) (devicewire.SearchSession, int, bool, bool) {
	snippet := strings.Repeat("x", searchResultCap/4)
	hits := make([]devicewire.SearchHit, 6)
	for i := range hits {
		hits[i].Snippet = snippet
	}
	return devicewire.SearchSession{SessionID: "wanted", Hits: hits, MoreHits: 1}, len(hits) * len(snippet), false, true
}

// Hits past the size cap are cut from a scoped answer and counted: the session is never dropped whole, which would
// read as "searched, nothing found".
func TestScanScopedKeepsTheHitsThatFit(t *testing.T) {
	src := &bigHitSource{rapidSearchSource{cands: []SearchCandidate{{ID: "wanted", Harness: "claude"}}}}
	reply := Scan(context.Background(), src, []string{"x"}, devicewire.SessionsSearchParams{Query: "x", SessionID: "wanted"}, 1)
	if len(reply.Sessions) != 1 || len(reply.Sessions[0].Hits) != 4 || reply.Sessions[0].MoreHits != 3 {
		t.Fatalf("scoped answer over the cap = %+v", reply)
	}
	if across := Scan(context.Background(), src, []string{"x"}, devicewire.SessionsSearchParams{Query: "x"}, 1); len(across.Sessions) != 0 || !across.More {
		t.Fatalf("cross-session answer over the cap: %d sessions, more=%v", len(across.Sessions), across.More)
	}
}
