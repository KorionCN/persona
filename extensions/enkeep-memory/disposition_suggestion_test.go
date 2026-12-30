package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/ledger"
)

func TestCorrectionListSuggestionUsesOnlyDailyMapJudgment(t *testing.T) {
	const day = "2026-12-29"
	mk := func(id string, sug *entry.LedgerMapSuggestion) *entry.Entry {
		e := dispEntry(id, day)
		e.LedgerMapSuggestion = sug
		return e
	}
	entries := map[string]*entry.Entry{}
	for _, e := range []*entry.Entry{
		mk("entry-none", nil),
		mk("entry-merge", &entry.LedgerMapSuggestion{Action: "attach", RuleID: "rule-sug", Day: day}),
		mk("entry-new", &entry.LedgerMapSuggestion{Action: "new", Scope: "project:synthetic", Day: day}),
		mk("entry-skip", &entry.LedgerMapSuggestion{Action: "skip", Day: day}),
		mk("entry-stale", &entry.LedgerMapSuggestion{Action: "new", Day: "2026-12-28"}),
	} {
		entries[e.ID] = e
	}
	rule := dispRule("rule-sug", ledger.StatusProposed)
	a, _ := newDispositionApp(t, entries, rule)
	raw, _ := json.Marshal(correctionListArgs{State: "pending", Limit: 50})
	text, err := a.callTool(context.Background(), "enkeep_correction_list", raw)
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatal(err)
	}
	byID := map[string]map[string]any{}
	for _, item := range out.Items {
		byID[item["correction_id"].(string)] = item
	}
	if got := byID["entry-none"]["suggestion"]; got != nil {
		t.Fatalf("unmapped suggestion = %#v, want null", got)
	}
	if reason, _ := byID["entry-none"]["suggestion_reason"].(string); !strings.Contains(reason, "not processed") {
		t.Fatalf("unmapped reason = %q", reason)
	}
	merge, _ := byID["entry-merge"]["suggestion"].(map[string]any)
	if merge["action"] != "merge" || merge["rule_id"] != "rule-sug" {
		t.Fatalf("merge suggestion = %#v", merge)
	}
	newSug, _ := byID["entry-new"]["suggestion"].(map[string]any)
	if newSug["action"] != "new" || newSug["scope"] != "project:synthetic" {
		t.Fatalf("new suggestion = %#v", newSug)
	}
	if got := byID["entry-skip"]["suggestion"]; got != nil {
		t.Fatalf("skip must not become a discard suggestion: %#v", got)
	}
	if reason, _ := byID["entry-skip"]["suggestion_reason"].(string); !strings.Contains(reason, "not a judgment") {
		t.Fatalf("skip reason = %q", reason)
	}
	if got := byID["entry-stale"]["suggestion"]; got != nil {
		t.Fatalf("stale suggestion = %#v, want null", got)
	}
}
