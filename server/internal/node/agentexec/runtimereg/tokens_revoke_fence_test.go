package runtimereg_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/node/agentexec/runtimereg"
	"pgregory.net/rapid"
)

func TestRevokeForSessionAndAbortedConsumeFence(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	book := map[string]*runtimereg.PendingToken[string]{}

	rec := runtimereg.NewToken("h1", "tok-revoked", "inbox", "claude", "/w", "guest", []string{"Read"}, "", "sess-1", false, 1, now, time.Minute)
	runtimereg.Begin(book, rec, now)

	runtimereg.RevokeForSession(book, "sess-1", func(r *runtimereg.PendingToken[string]) bool {
		return r.Host() == "h1"
	})
	if !*rec.AbortFlag() {
		t.Fatal("RevokeForSession did not set AbortFlag on revoked unattested token")
	}
	if runtimereg.RecordAttested(rec, "sess-1") {
		t.Fatal("RecordAttested succeeded on token revoked by RevokeForSession")
	}

	// An aborted origin token still in the book must not be consumable.
	abortedOrigin := runtimereg.NewToken("h1", "tok-aborted-o", "inbox", "claude", "/w", "", nil, "", "sess-2", false, 2, now, time.Minute)
	runtimereg.Begin(book, abortedOrigin, now)
	abortedOrigin.SetAborted(true)
	if _, err := runtimereg.ConsumeOrigin(book, "h1", "tok-aborted-o", "inbox", "sess-2", now); err == nil {
		t.Fatal("ConsumeOrigin accepted a token marked aborted")
	}

	// An aborted guest token still in the book must not be consumable.
	abortedGuest := runtimereg.NewToken("h1", "tok-aborted-g", "", "claude", "/w", "visitor", []string{"Read"}, "", "sess-3", false, 3, now, time.Minute)
	runtimereg.Begin(book, abortedGuest, now)
	abortedGuest.SetAborted(true)
	if _, err := runtimereg.ConsumeGuest(book, "h1", "tok-aborted-g", "visitor", []string{"Read"}, "sess-3", now); err == nil {
		t.Fatal("ConsumeGuest accepted a token marked aborted")
	}

	// Capacity eviction in Begin must also abort the evicted unattested token.
	full := map[string]*runtimereg.PendingToken[string]{}
	var oldest *runtimereg.PendingToken[string]
	for i := range 256 {
		key := fmt.Sprintf("ev-%03d", i)
		r := runtimereg.NewToken("h1", key, "inbox", "claude", "/w", "", nil, "", "s", false, 1, now, time.Minute)
		if i == 0 {
			oldest = r
		}
		full[key] = r
	}
	incoming := runtimereg.NewToken("h1", "ev-999", "inbox", "claude", "/w", "", nil, "", "s", false, 1, now, time.Minute)
	runtimereg.Begin(full, incoming, now)
	if !*oldest.AbortFlag() || runtimereg.RecordAttested(oldest, "s") {
		t.Fatal("Begin eviction did not fence evicted unattested token")
	}
}

func TestRapidTokenRevocationAndAbortLifecycleInvariants(t *testing.T) {
	t.Setenv("RAPID_CHECKS", "100")
	base := time.Unix(1_700_000_000, 0).UTC()

	rapid.Check(t, func(rt *rapid.T) {
		now := base
		book := map[string]*runtimereg.PendingToken[string]{}
		isGuest := rapid.Bool().Draw(rt, "is_guest")
		sid := "sess-" + rapid.StringMatching(`[a-z0-9]{4}`).Draw(rt, "sid")
		tok := "tok-" + rapid.StringMatching(`[a-z0-9]{6}`).Draw(rt, "tok")
		rec := runtimereg.NewToken("h1", tok, "inbox", "claude", "/w", "visitor", []string{"Read"}, "", sid, false, 1, now, time.Minute)
		runtimereg.Begin(book, rec, now)

		action := rapid.SampledFrom([]string{"revoke", "abort", "set_aborted", "expire_consume", "expire_begin"}).Draw(rt, "action")
		switch action {
		case "revoke":
			runtimereg.RevokeForSession(book, sid, func(r *runtimereg.PendingToken[string]) bool { return r.Host() == "h1" })
		case "abort":
			runtimereg.Abort(book, rec)
		case "set_aborted":
			rec.SetAborted(true)
		case "expire_consume":
			now = now.Add(2 * time.Minute)
		case "expire_begin":
			now = now.Add(2 * time.Minute)
			other := runtimereg.NewToken("h1", "tok-other", "inbox", "claude", "/w", "visitor", []string{"Read"}, "", "other", false, 2, now, time.Minute)
			runtimereg.Begin(book, other, now)
		}

		var err error
		if isGuest {
			_, err = runtimereg.ConsumeGuest(book, "h1", tok, "visitor", []string{"Read"}, sid, now)
		} else {
			_, err = runtimereg.ConsumeOrigin(book, "h1", tok, "inbox", sid, now)
		}
		if err == nil {
			rt.Fatalf("action=%s guest=%v: invalidated token was still consumed", action, isGuest)
		}
		if !*rec.AbortFlag() {
			rt.Fatalf("action=%s: AbortFlag is false after invalidation", action)
		}
		if runtimereg.RecordAttested(rec, sid) {
			rt.Fatalf("action=%s: RecordAttested succeeded after invalidation", action)
		}
	})
}
