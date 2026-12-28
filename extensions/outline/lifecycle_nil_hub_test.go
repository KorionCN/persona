package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/nwverse/persona/sdk/go/ext"
	"github.com/nwverse/persona/sdk/go/wire"
)

func outlineInitReq(dir, rawURL, token string) *ext.Init {
	cfg, _ := json.Marshal(map[string]string{"instance_url": rawURL})
	secrets := map[string]string{}
	if token != "" {
		secrets["api_token"] = token
	}
	return &ext.Init{InitializeParams: wire.InitializeParams{
		Config:    cfg,
		Secrets:   secrets,
		Extension: &wire.ExtensionInfo{DataDir: dir},
	}}
}

func TestInitWithNilHubDoesNotPanicOnCreateDocument(t *testing.T) {
	f := newFakeOutline(t)
	a := newApp()
	if _, err := a.init(context.Background(), outlineInitReq(t.TempDir(), f.srv.URL, testToken), nil); err != nil {
		t.Fatal(err)
	}
	_, hub, _ := a.snapshot()
	if hub != nil {
		t.Fatalf("nil *ext.Hub stored as non-nil interface (%T)", hub)
	}
	args := []byte(`{"collection_id":"` + collectionID + `","title":"Nil hub check","text":"Verify nil hub does not panic on create."}`)
	out, err := a.doAction(context.Background(), "req-nil-hub-1", "outline_create_document", args)
	if err != nil {
		t.Fatalf("doAction failed: %v", err)
	}
	if out["text"] == "" {
		t.Fatal("expected non-empty result text")
	}
}

func TestFailedInitClearsPreviousCredentials(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "data": []any{}, "pagination": map[string]any{"offset": 0, "limit": 25}})
	}))
	defer srv.Close()

	cases := []struct {
		name  string
		url   string
		token string
	}{
		{name: "non-https remote url", url: "http://remote.example.com", token: testToken},
		{name: "invalid token control char", url: srv.URL, token: "bad\ntoken"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hits.Store(0)
			dir := t.TempDir()
			a := newApp()
			if _, err := a.init(context.Background(), outlineInitReq(dir, srv.URL, testToken), nil); err != nil {
				t.Fatal(err)
			}
			if _, err := a.init(context.Background(), outlineInitReq(dir, tc.url, tc.token), nil); err == nil {
				t.Fatalf("expected init error for %s", tc.name)
			}
			if st := a.status(); st["state"] != "not_configured" {
				t.Fatalf("status after failed init = %+v, want not_configured", st)
			}
			if _, err := a.callTool(context.Background(), "outline_collections", []byte(`{}`)); err == nil {
				t.Fatal("callTool succeeded using stale credentials after failed init")
			}
			if got := hits.Load(); got != 0 {
				t.Fatalf("old server received %d requests after failed init", got)
			}
		})
	}
}
