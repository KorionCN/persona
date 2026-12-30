package main

import (
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func testConfig() Config {
	return Config{
		BackendURL: "https://relay.example.com", TargetURL: "http://127.0.0.1:18660",
		Channel: strings.Repeat("a", 64), AgentToken: strings.Repeat("b", 64),
		ClientToken: strings.Repeat("c", 64), AccessID: strings.Repeat("d", 64),
		AccessSecret: strings.Repeat("e", 64),
	}
}

func TestConfigValidation(t *testing.T) {
	cfg := testConfig()
	if err := cfg.validate(); err != nil {
		t.Fatal(err)
	}
	cfg.TargetURL = "http://host.persona.internal:18660"
	if err := cfg.validate(); err != nil {
		t.Fatalf("sandbox host must be accepted: %v", err)
	}
	for name, change := range map[string]func(*Config){
		"plain backend":        func(c *Config) { c.BackendURL = "http://relay.example.com" },
		"backend path":         func(c *Config) { c.BackendURL = "https://relay.example.com/relay" },
		"backend query":        func(c *Config) { c.BackendURL = "https://relay.example.com?access_secret=private" },
		"backend userinfo":     func(c *Config) { c.BackendURL = "https://user@relay.example.com" },
		"public target":        func(c *Config) { c.TargetURL = "http://example.com" },
		"target path":          func(c *Config) { c.TargetURL = "http://127.0.0.1:18660/api" },
		"target query":         func(c *Config) { c.TargetURL = "http://127.0.0.1:18660/?x=1" },
		"uppercase credential": func(c *Config) { c.AccessID = strings.Repeat("A", 64) },
		"short credential":     func(c *Config) { c.AccessSecret = "abc" },
	} {
		t.Run(name, func(t *testing.T) {
			bad := testConfig()
			change(&bad)
			if bad.validate() == nil {
				t.Fatal("invalid configuration was accepted")
			}
		})
	}
}

func TestAgentHandshakeKeepsAccessCredentialsOutOfURL(t *testing.T) {
	cfg := testConfig()
	raw, err := cfg.agentURL()
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "wss" || u.Path != "/relay/agent" {
		t.Fatalf("unexpected agent endpoint: %v %q", err, u.Path)
	}
	if u.Query().Get("channel") != cfg.Channel || u.Query().Get("agent_token") != cfg.AgentToken || u.Query().Get("client_token") != cfg.ClientToken {
		t.Fatal("channel capabilities missing")
	}
	if strings.Contains(raw, cfg.AccessID) || strings.Contains(raw, cfg.AccessSecret) {
		t.Fatal("access credential leaked into URL")
	}
	headers := accessHeaders(cfg)
	if headers.Get("CF-Access-Client-Id") != cfg.AccessID || headers.Get("CF-Access-Client-Secret") != cfg.AccessSecret {
		t.Fatal("access handshake headers missing")
	}
	cfg.BackendURL += "?_kpt=preview&_v=1"
	if err := cfg.validate(); err != nil {
		t.Fatalf("Kimi preview parameters refused: %v", err)
	}
	raw, err = cfg.agentURL()
	if err != nil {
		t.Fatal(err)
	}
	u, _ = url.Parse(raw)
	if u.Query().Get("_kpt") != "preview" || u.Query().Get("_v") != "1" || u.Query().Get("channel") != cfg.Channel {
		t.Fatal("preview or channel query parameters were lost")
	}
	client := cfg.clientURL("/r/channel/client/api/v1")
	parsedClient, _ := url.Parse(client)
	if parsedClient.Path != "/r/channel/client/api/v1" || parsedClient.Query().Get("_kpt") != "preview" {
		t.Fatal("public preview URL was constructed incorrectly")
	}
}

func TestOnlyCanonicalNonAdminAPIPathsAreAllowed(t *testing.T) {
	for _, path := range []string{"/api/v1/health", "/api/v1/conversations?limit=2", "/api/v1/ws?device=android"} {
		if !validAPIPath(path, false) {
			t.Errorf("valid path refused: %q", path)
		}
	}
	for _, path := range []string{
		"", "/health", "/api/v1/admin", "/api/v1/admin/users", "/api/v1/%61dmin",
		"/api/v1/../admin", "/api/v1/%2e%2e/admin", "/api/v1//admin", "/api/v1/machines#fragment",
		"https://example.com/api/v1/machines", "//example.com/api/v1/machines", "/api/v1/a\\b",
	} {
		if validAPIPath(path, false) {
			t.Errorf("invalid path accepted: %q", path)
		}
	}
	if !validAPIPath("/api/v1/ws?device=android", true) || validAPIPath("/api/v1/conversations", true) {
		t.Fatal("logical WebSocket path restriction failed")
	}
}

func TestHeaderFiltering(t *testing.T) {
	headers := filteredHeaders(map[string]string{
		"Authorization": "Bearer test", "X-Persona-Client": "android", "Cookie": "private",
		"X-Forwarded-For": "attacker", "Bad": "ok", "Long": strings.Repeat("x", 16<<10+1),
	}, safeRequestHeaders)
	if headers.Get("authorization") != "Bearer test" || headers.Get("x-persona-client") != "android" {
		t.Fatal("required headers missing")
	}
	for _, name := range []string{"cookie", "x-forwarded-for", "bad", "long"} {
		if headers.Get(name) != "" {
			t.Errorf("unsafe header forwarded: %s", name)
		}
	}
}

func TestPrivateConfigAndURLFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	cfg := testConfig()
	raw, _ := json.Marshal(cfg)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := readPrivateConfig(path)
	if err != nil || loaded.Channel != cfg.Channel {
		t.Fatalf("private config rejected: %v", err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := readPrivateConfig(path); err == nil {
		t.Fatal("world-readable credentials accepted")
	}
	urlPath := filepath.Join(dir, "url")
	if err := writePrivateURL(urlPath, "https://relay.example.com/r/private"); err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(urlPath)
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("URL file permissions are %o", info.Mode().Perm())
	}
}
