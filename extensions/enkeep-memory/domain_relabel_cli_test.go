package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/model"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/store"
)

type stubCLIRelabelModel struct{}

func (stubCLIRelabelModel) Complete(_ context.Context, r model.Request) (model.Response, error) {
	var req struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(r.User), &req); err != nil {
		return model.Response{}, err
	}
	var res []map[string]any
	for _, it := range req.Items {
		switch it.ID {
		case "w-life":
			res = append(res, map[string]any{"id": it.ID, "verdict": "life", "categories": []string{"legal_id"}, "reason": "visa"})
		case "j-clean":
			res = append(res, map[string]any{"id": it.ID, "verdict": "work", "categories": []string{}, "reason": "eng_rule"})
		default:
			res = append(res, map[string]any{"id": it.ID, "verdict": "work", "categories": []string{}, "reason": "work"})
		}
	}
	b, _ := json.Marshal(map[string]any{"results": res})
	return model.Response{Text: string(b), Model: "gemini-4-neon"}, nil
}

func TestRunDomainRelabelCommandApplyRepeatAndRollback(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	st.S.Entries["w-life"] = &entry.Entry{
		ID: "w-life", Facet: entry.World, Grain: entry.Action, Status: entry.Stable,
		Domain: entry.Work, Text: "personal passport note", First: "2026-12-20", Last: "2026-12-20",
	}
	st.S.Entries["j-clean"] = &entry.Entry{
		ID: "j-clean", Facet: entry.Judgement, Grain: entry.Action, Status: entry.Stable,
		Domain: entry.Work, Categories: []entry.Category{{Name: entry.CatHealth, By: entry.ByModel}},
		Text: "service healthcheck engineering rule", First: "2026-12-20", Last: "2026-12-20",
	}
	if err := st.Save(); err != nil {
		t.Fatalf("save: %v", err)
	}

	mapPath := filepath.Join(dir, "map.json")
	cachePath := filepath.Join(dir, "cache.jsonl")

	// Dry-run does not modify state.
	var buf bytes.Buffer
	if err := runDomainRelabelCommand([]string{"-state", dir, "-dry-run", "-map-out", mapPath, "-cache", cachePath, "-json"}, &buf, stubCLIRelabelModel{}); err != nil {
		t.Fatalf("dry-run: %v", err)
	}
	stCheck, _ := store.Open(dir)
	if stCheck.S.Entries["w-life"].Domain != entry.Work || stCheck.S.DomainRelabelVersion != 0 {
		t.Fatalf("dry-run modified state")
	}

	// Apply writes mapping and updates labels + relabel version.
	buf.Reset()
	if err := runDomainRelabelCommand([]string{"-state", dir, "-apply", "-map-out", mapPath, "-cache", cachePath, "-json"}, &buf, stubCLIRelabelModel{}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	info, err := os.Stat(mapPath)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("mapping file mode want 0600, err=%v mode=%v", err, info.Mode().Perm())
	}
	stAfter, _ := store.Open(dir)
	if stAfter.S.Entries["w-life"].Domain != entry.Life || len(stAfter.S.Entries["j-clean"].Categories) != 0 || stAfter.S.DomainRelabelVersion != 1 {
		t.Fatalf("apply mismatch: life=%+v clean=%+v ver=%d", stAfter.S.Entries["w-life"], stAfter.S.Entries["j-clean"], stAfter.S.DomainRelabelVersion)
	}

	// Rollback restores exact pre-relabel state.
	buf.Reset()
	if err := runDomainRelabelCommand([]string{"-state", dir, "-rollback", mapPath, "-json"}, &buf, nil); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	stBack, _ := store.Open(dir)
	if stBack.S.Entries["w-life"].Domain != entry.Work || len(stBack.S.Entries["j-clean"].Categories) != 1 || stBack.S.DomainRelabelVersion != 0 {
		t.Fatalf("rollback mismatch: life=%+v clean=%+v ver=%d", stBack.S.Entries["w-life"], stBack.S.Entries["j-clean"], stBack.S.DomainRelabelVersion)
	}
}
