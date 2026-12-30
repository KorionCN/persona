package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/coder/websocket"
)

type relayMessage struct {
	HandoffID     string `json:"handoff_id,omitempty"`
	RelayProtocol int    `json:"relay_protocol,omitempty"`
	Aborted       bool   `json:"aborted,omitempty"`
	payload       []byte
	Type          string            `json:"type"`
	Operation     string            `json:"operation,omitempty"`
	RequestID     string            `json:"request_id,omitempty"`
	StreamID      string            `json:"stream_id,omitempty"`
	MessageID     string            `json:"message_id,omitempty"`
	Path          string            `json:"path,omitempty"`
	Method        string            `json:"method,omitempty"`
	Headers       map[string]string `json:"headers,omitempty"`
	BodySize      int64             `json:"body_size,omitempty"`
	Data          string            `json:"data,omitempty"`
	Encoding      string            `json:"encoding,omitempty"`
	Final         bool              `json:"final,omitempty"`
	Status        int               `json:"status,omitempty"`
	OK            bool              `json:"ok,omitempty"`
	Protocol      string            `json:"protocol,omitempty"`
	Code          int               `json:"code,omitempty"`
	Reason        string            `json:"reason,omitempty"`
	TS            json.RawMessage   `json:"ts,omitempty"`
	Channel       string            `json:"channel,omitempty"`
	RelayPath     string            `json:"relay_path,omitempty"`
	ProxyPath     string            `json:"proxy_path,omitempty"`
}

func (a *agent) dialRelay(ctx context.Context, previous string) (*websocket.Conn, relayMessage, error) {
	path, offer := "/relay/agent", "1"
	if previous != "" {
		path, offer = "/relay/agent/renew", previous
	}
	endpoint, err := a.cfg.agentEndpoint(path)
	if err != nil {
		return nil, relayMessage{}, err
	}
	dialCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	headers := accessHeaders(a.cfg)
	headers.Set("X-Persona-Relay-Protocol", "2")
	headers.Set("X-Persona-Relay-Handoff", offer)
	control, response, err := websocket.Dial(dialCtx, endpoint, &websocket.DialOptions{
		HTTPClient: a.client, HTTPHeader: headers,
	})
	if response != nil && response.Body != nil {
		_ = response.Body.Close()
	}
	if err != nil {
		return nil, relayMessage{}, errors.New("relay handshake failed")
	}
	control.SetReadLimit(maxControlFrame)
	kind, raw, err := control.Read(dialCtx)
	if err != nil {
		_ = control.CloseNow()
		return nil, relayMessage{}, errors.New("relay readiness failed")
	}
	var ready relayMessage
	if kind != websocket.MessageText || json.Unmarshal(raw, &ready) != nil ||
		(ready.RelayProtocol != 0 && ready.RelayProtocol != 1 && ready.RelayProtocol != protocolV2) ||
		(ready.HandoffID != "" && (ready.RelayProtocol != protocolV2 || !validChunkID(ready.HandoffID))) ||
		(previous != "" && (ready.HandoffID == "" || ready.HandoffID == previous || ready.ProxyPath != "/r/"+a.cfg.Channel+"/"+a.cfg.ClientToken)) ||
		ready.Type != "ready" || ready.Channel != a.cfg.Channel ||
		!strings.HasPrefix(ready.ProxyPath, "/r/") || strings.ContainsAny(ready.ProxyPath, "\r\n") {
		_ = control.CloseNow()
		return nil, relayMessage{}, errors.New("relay returned invalid readiness")
	}
	return control, ready, nil
}

func (a *agent) runOnce(ctx context.Context) error {
	control, ready, err := a.dialRelay(ctx, "")
	if err != nil {
		return err
	}
	if a.cfg.URLFile != "" {
		clientURL := a.cfg.clientURL(ready.ProxyPath)
		if clientURL == "" {
			_ = control.CloseNow()
			return errors.New("relay returned invalid public path")
		}
		if err := writePrivateURL(a.cfg.URLFile, clientURL); err != nil {
			_ = control.CloseNow()
			return err
		}
	}
	session := newSession(ctx, a.cfg, a.client, control)
	session.v2 = ready.RelayProtocol == protocolV2
	fmt.Fprintf(os.Stderr, "kimi-relay: connected protocol=v%d\n", max(1, ready.RelayProtocol))
	defer session.close()
	if ready.HandoffID != "" {
		go session.renewLoop(a, ready.HandoffID, 4*time.Minute)
	}
	return &sessionError{err: session.serve()}
}

type sessionError struct{ err error }

func (e *sessionError) Error() string { return e.err.Error() }

func writePrivateURL(path, value string) error {
	if err := os.Chmod(path, 0o600); err != nil && !os.IsNotExist(err) {
		return errors.New("cannot secure relay URL file")
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return errors.New("cannot write relay URL file")
	}
	ok := false
	defer func() {
		_ = file.Close()
		if !ok {
			_ = os.Remove(path)
		}
	}()
	if _, err := file.WriteString(value + "\n"); err != nil {
		return errors.New("cannot write relay URL file")
	}
	ok = true
	return nil
}
