package main

import (
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
)

const (
	maxRequestBody  = 16 << 20
	maxResponseBody = 64 << 20
	maxWSMessage    = 4 << 20
	bodyChunk       = 64 << 10
	maxControlFrame = 1 << 20
	maxHTTPRequests = 32
	maxWSStreams    = 16
)

func (c Config) validate() error {
	if err := validateBackend(c.BackendURL); err != nil {
		return err
	}
	if err := validateTarget(c.TargetURL); err != nil {
		return err
	}
	for _, value := range []string{c.Channel, c.AgentToken, c.ClientToken, c.AccessID, c.AccessSecret} {
		if !validHex64(value) {
			return errors.New("relay capabilities and access credentials must be 64 lowercase hexadecimal characters")
		}
	}
	return nil
}

func validHex64(value string) bool {
	if len(value) != 64 || strings.ToLower(value) != value {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func validateBackend(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return errors.New("backend must be an HTTPS origin")
	}
	if u.RawQuery != "" {
		query, err := url.ParseQuery(u.RawQuery)
		if err != nil || len(query) > 2 {
			return errors.New("backend query is invalid")
		}
		for key, values := range query {
			if (key != "_kpt" && key != "_v") || len(values) != 1 || values[0] == "" {
				return errors.New("backend query must contain only Kimi preview parameters")
			}
		}
	}
	if u.EscapedPath() != "" && u.EscapedPath() != "/" {
		return errors.New("backend must not contain a path")
	}
	return nil
}

func validateTarget(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("target must be a loopback HTTP origin")
	}
	host := u.Hostname()
	ip := net.ParseIP(host)
	if host != "localhost" && host != "host.persona.internal" && (ip == nil || !ip.IsLoopback()) {
		return errors.New("target must name the local Persona hub")
	}
	if u.EscapedPath() != "" && u.EscapedPath() != "/" {
		return errors.New("target must not contain a path")
	}
	return nil
}

func (c Config) agentURL() (string, error) {
	return c.agentEndpoint("/relay/agent")
}

func (c Config) agentEndpoint(path string) (string, error) {
	u, err := url.Parse(c.BackendURL)
	if err != nil {
		return "", errors.New("invalid backend")
	}
	u.Scheme = "wss"
	u.Path = path
	u.RawPath = ""
	q := u.Query()
	q.Set("channel", c.Channel)
	q.Set("agent_token", c.AgentToken)
	q.Set("client_token", c.ClientToken)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func (c Config) clientURL(proxyPath string) string {
	u, err := url.Parse(c.BackendURL)
	if err != nil {
		return ""
	}
	u.Path = proxyPath
	u.RawPath = ""
	u.Fragment = ""
	return u.String()
}

func accessHeaders(cfg Config) http.Header {
	h := make(http.Header)
	h.Set("CF-Access-Client-Id", cfg.AccessID)
	h.Set("CF-Access-Client-Secret", cfg.AccessSecret)
	return h
}

func validID(id string) bool {
	return len(id) > 0 && len(id) <= 100 && !strings.ContainsAny(id, "\r\n\x00")
}

func validAPIPath(raw string, websocket bool) bool {
	if len(raw) == 0 || len(raw) > 16<<10 || !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") || strings.Contains(raw, "#") {
		return false
	}
	u, err := url.ParseRequestURI(raw)
	if err != nil || u.IsAbs() || u.Host != "" || u.Fragment != "" {
		return false
	}
	decoded, err := url.PathUnescape(u.EscapedPath())
	if err != nil || !strings.HasPrefix(decoded, "/api/v1/") || strings.ContainsAny(decoded, "\\\x00") {
		return false
	}
	if decoded == "/api/v1/admin" || strings.HasPrefix(decoded, "/api/v1/admin/") {
		return false
	}
	for _, segment := range strings.Split(decoded, "/")[1:] {
		if segment == "" || segment == "." || segment == ".." {
			return false
		}
	}
	return !websocket || decoded == "/api/v1/ws"
}

var allowedMethods = map[string]bool{
	http.MethodGet: true, http.MethodHead: true, http.MethodPost: true,
	http.MethodPut: true, http.MethodPatch: true, http.MethodDelete: true, http.MethodOptions: true,
}

var safeRequestHeaders = map[string]bool{
	"authorization": true, "accept": true, "accept-language": true, "content-type": true,
	"if-none-match": true, "if-modified-since": true, "range": true,
	"cf-access-client-id": true, "cf-access-client-secret": true,
}

var safeResponseHeaders = map[string]bool{
	"content-type": true, "cache-control": true, "etag": true, "last-modified": true,
	"retry-after": true, "content-disposition": true, "accept-ranges": true, "content-range": true,
}

var safeWSHeaders = map[string]bool{
	"authorization": true, "sec-websocket-protocol": true, "origin": true,
	"cf-access-client-id": true, "cf-access-client-secret": true,
}

func filteredHeaders(headers map[string]string, allowed map[string]bool) http.Header {
	out := make(http.Header)
	for rawName, value := range headers {
		name := strings.ToLower(rawName)
		if len(name) > 100 || len(value) > 16<<10 || strings.ContainsAny(value, "\r\n") {
			continue
		}
		if allowed[name] || strings.HasPrefix(name, "x-persona-") {
			out.Set(name, value)
		}
	}
	return out
}

func localURL(rawTarget, requestPath string, websocket bool) (string, error) {
	if !validAPIPath(requestPath, websocket) {
		return "", errors.New("invalid API path")
	}
	u, err := url.Parse(rawTarget)
	if err != nil {
		return "", errors.New("invalid target")
	}
	if websocket {
		if u.Scheme == "https" {
			u.Scheme = "wss"
		} else {
			u.Scheme = "ws"
		}
	}
	base := strings.TrimSuffix(u.String(), "/")
	if !strings.HasPrefix(base, "http") && !strings.HasPrefix(base, "ws") {
		return "", fmt.Errorf("invalid target scheme")
	}
	return base + requestPath, nil
}
