package telemetry

import (
	"strings"
	"testing"

	"pgregory.net/rapid"
)

func TestTextHidesLongNestedAndMultilineBracketedIdentifiers(t *testing.T) {
	e := NewEgress(hostName, userName)
	for _, tc := range []struct {
		name string
		in   string
		gone []string
		want string
	}{
		{
			name: "peer list longer than 64 bytes",
			in:   "relay: peers [studio-west-alpha studio-east-beta corp-laptop-charlie dev-workstation-delta] up",
			gone: []string{"studio-west-alpha", "studio-east-beta", "corp-laptop-charlie", "dev-workstation-delta"},
			want: "relay: peers [<machine>] up",
		},
		{
			name: "single long bracketed hostname over 64 bytes",
			in:   "[workstation-prod-engineering-carol-macbook-pro-california-west-corp] relay up",
			gone: []string{"workstation-prod-engineering", "carol", "california"},
			want: "[<machine>] relay up",
		},
		{
			name: "nested bracket hiding outer machine around kept token",
			in:   "relay: [corp-office-mbp [slot a]] connection lost",
			gone: []string{"corp-office-mbp"},
			want: "relay: [<machine>] connection lost",
		},
		{
			name: "nested bracket hiding outer and inner machines",
			in:   "relay: [cluster-west [node-alpha] [node-beta]] degraded",
			gone: []string{"cluster-west", "node-alpha", "node-beta"},
			want: "relay: [<machine>] degraded",
		},
		{
			name: "multiline bracketed peer list",
			in:   "relay: peers [\nstudio-west\ntower-b\n] up",
			gone: []string{"studio-west", "tower-b"},
			want: "relay: peers [<machine>] up",
		},
		{
			name: "request line keeps id while scrubbing long trailing bracket",
			in:   "[bc110a64] GET /api/v1/x peer=[workstation-prod-engineering-carol-macbook-pro-california-west-corp] -> 503",
			gone: []string{"workstation-prod-engineering", "carol"},
			want: "[bc110a64] GET <path> peer=[<machine>] -> 503",
		},
		{
			name: "kept bracket followed by long machine bracket",
			in:   "[slot a] [workstation-prod-engineering-carol-macbook-pro-california-west-corp] ready",
			gone: []string{"workstation-prod-engineering", "carol"},
			want: "[slot a] [<machine>] ready",
		},
		{
			name: "empty brackets remain intact",
			in:   "relay: peers [] ready",
			want: "relay: peers [] ready",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := e.Text(tc.in)
			for _, secret := range tc.gone {
				if strings.Contains(got, secret) {
					t.Errorf("Text(%q) = %q, leaked %q", tc.in, got, secret)
				}
			}
			if got != tc.want {
				t.Errorf("Text(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestPropertyBracketedSecretsNeverLeak(t *testing.T) {
	e := NewEgress(hostName, userName)
	rapid.Check(t, func(rt *rapid.T) {
		// Generate 1..6 distinct host-like tokens (guaranteed not to match keptBracket because of '-')
		// whose combined length can be well over 64 bytes.
		count := rapid.IntRange(1, 6).Draw(rt, "count")
		tokens := make([]string, count)
		for i := range count {
			prefix := rapid.StringMatching(`[a-z]{4,10}`).Draw(rt, "prefix")
			suffix := rapid.StringMatching(`[a-z]{4,10}`).Draw(rt, "suffix")
			tokens[i] = prefix + "-" + suffix
		}
		sep := rapid.SampledFrom([]string{" ", "\n", " [slot a] ", " [reported] "}).Draw(rt, "sep")
		body := strings.Join(tokens, sep)
		if rapid.Bool().Draw(rt, "padLong") {
			body += "-" + strings.Repeat("host", 18)
		}
		line := "relay: [" + body + "] failed"
		got := e.Text(line)
		if got != "relay: [<machine>] failed" {
			rt.Fatalf("Text(%q) = %q; want %q", line, got, "relay: [<machine>] failed")
		}
		for _, tok := range tokens {
			if strings.Contains(got, tok) {
				rt.Fatalf("Text(%q) = %q; leaked token %q", line, got, tok)
			}
		}
	})
}
