package larkgate

import (
	"fmt"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/proto"
	"pgregory.net/rapid"
)

func TestBoundaryChecksResistCaseAndPercentEncodingEvasion(t *testing.T) {
	outboundCalls := []LarkCall{
		{Method: "POST", Path: "/open-apis/im/v1/Messages"},
		{Method: "POST", Path: "/open-apis/im/v1/%6dessages"},
		{Method: "POST", Path: "/open-apis/im/v1/%256dessages"},
		{Method: "POST", Path: "/open-apis/im/v1/%4dessages"},
		{Method: "POST", Path: "/api/v1/docs/123/Comments"},
		{Method: "POST", Path: "/api/v1/docs/123/%63omments"},
		{Method: "POST", Path: "/api/v1/mail/me/Send"},
		{Method: "POST", Path: "/api/v1/mail/me/%73end"},
		{CLI: true, Method: "POST", Path: "/open-apis/im/v1/%6dessages"},
	}
	for _, c := range outboundCalls {
		if LarkBypassSafe(c) {
			t.Errorf("LarkBypassSafe(%s %s) = true, want false", c.Method, c.Path)
		}
	}

	deletionCalls := []LarkCall{
		{Method: "POST", Path: "/api/v1/items/Delete"},
		{Method: "POST", Path: "/api/v1/items/%64elete"},
		{Method: "POST", Path: "/api/v1/items/%2564elete"},
		{Method: "POST", Path: "/api/v1/items/Remove"},
		{Method: "POST", Path: "/api/v1/items/%72emove"},
		{Method: "POST", Path: "/api/v1/items/Trash"},
		{Method: "POST", Path: "/api/v1/items/Recall"},
		{Method: "GET", Path: "/api/v1/items/Delete"},
		{Method: "GET", Path: "/api/v1/items/%64elete"},
		{Method: "GET", Path: "/api/v1/items/Delete?force=1"},
	}
	cfg := proto.AssistantLark{
		Gates: []proto.CommandGate{{Command: "ex"}},
	}
	for _, c := range deletionCalls {
		if !LarkDeletionCall(c) {
			t.Errorf("LarkDeletionCall(%s %s) = false, want true", c.Method, c.Path)
		}
		if LarkBypassSafe(c) {
			t.Errorf("LarkBypassSafe(%s %s) = true, want false", c.Method, c.Path)
		}
		if c.Method == "GET" {
			c.Gate = 0
			if got := LarkDecision(cfg, c); got != "confirm" {
				t.Errorf("LarkDecision(%s %s) = %q, want confirm", c.Method, c.Path, got)
			}
		}
	}

	// Ordinary non-outbound, non-deletion write remains bypass-safe.
	ordinary := LarkCall{Method: "POST", Path: "/api/v1/docs/123/blocks"}
	if LarkDeletionCall(ordinary) {
		t.Fatalf("LarkDeletionCall(%+v) = true, want false", ordinary)
	}
	if !LarkBypassSafe(ordinary) {
		t.Fatalf("LarkBypassSafe(%+v) = false, want true", ordinary)
	}
}

func obfuscateToken(rt *rapid.T, word string) string {
	var b strings.Builder
	for i := 0; i < len(word); i++ {
		ch := word[i]
		if ch >= 'a' && ch <= 'z' && rapid.Bool().Draw(rt, fmt.Sprintf("upper_%d", i)) {
			ch -= 'a' - 'A'
		}
		mode := rapid.IntRange(0, 2).Draw(rt, fmt.Sprintf("enc_%d", i))
		switch mode {
		case 0:
			b.WriteByte(ch)
		case 1:
			fmt.Fprintf(&b, "%%%02x", ch)
		case 2:
			fmt.Fprintf(&b, "%%25%02x", ch)
		}
	}
	return b.String()
}

func TestRapidBoundaryObfuscationNeverBypasses(t *testing.T) {
	t.Setenv("RAPID_CHECKS", "120")
	rapid.Check(t, func(rt *rapid.T) {
		isDeletion := rapid.Bool().Draw(rt, "is_deletion")
		if isDeletion {
			kw := rapid.SampledFrom([]string{"delete", "remove", "trash", "recall"}).Draw(rt, "del_kw")
			method := rapid.SampledFrom([]string{"GET", "HEAD", "POST", "PUT", "PATCH"}).Draw(rt, "method")
			obf := obfuscateToken(rt, kw)
			c := LarkCall{Method: method, Path: "/api/v1/items/" + obf}
			if !LarkDeletionCall(c) {
				rt.Fatalf("LarkDeletionCall(%s %s) = false, want true", c.Method, c.Path)
			}
			if LarkBypassSafe(c) {
				rt.Fatalf("LarkBypassSafe(%s %s) = true, want false", c.Method, c.Path)
			}
			return
		}
		kw := rapid.SampledFrom([]string{"messages", "batch_messages", "threads"}).Draw(rt, "out_kw")
		method := rapid.SampledFrom([]string{"POST", "PUT", "PATCH"}).Draw(rt, "method")
		obf := obfuscateToken(rt, kw)
		c := LarkCall{Method: method, Path: "/open-apis/im/v1/" + obf}
		if LarkBypassSafe(c) {
			rt.Fatalf("LarkBypassSafe(%s %s) = true, want false", c.Method, c.Path)
		}
	})
}
