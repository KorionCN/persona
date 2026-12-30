package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/coder/websocket"
)

const exchangePath = "/api/v1/relay/pair"

type invitation struct {
	Hub     string `json:"hub"`
	FP      string `json:"fp"`
	Expires int64  `json:"expires"`
	Proof   string `json:"proof"`
}

// A separate stable channel avoids consuming a cloud channel slot per scan. Each new
// generation retires its predecessor. It never proxies requests to the local hub.
func (a *agent) enrollmentConfig(proof string) Config {
	derive := func(label string) string {
		mac := hmac.New(sha256.New, []byte(a.cfg.AgentToken))
		mac.Write([]byte("persona-relay-pair/v1/" + label + "/" + a.cfg.Channel))
		return hex.EncodeToString(mac.Sum(nil))
	}
	channel := derive("channel")
	return Config{BackendURL: a.cfg.BackendURL, TargetURL: a.cfg.TargetURL, Channel: channel,
		AgentToken: derive("agent"), ClientToken: derive("client"), AccessID: channel, AccessSecret: proof}
}

func (a *agent) pair(parent context.Context, input io.Reader, output io.Writer) error {
	var invite invitation
	invalid := errors.New("invalid enrollment")
	if json.NewDecoder(io.LimitReader(input, 2048)).Decode(&invite) != nil || !validID(invite.Hub) ||
		!validHex64(invite.Proof) || strings.Contains(a.cfg.BackendURL, "?") {
		return invalid
	}
	pin, err := base64.RawURLEncoding.Strict().DecodeString(invite.FP)
	if err != nil || len(pin) != 32 {
		return invalid
	}
	deadline := time.Unix(invite.Expires, 0)
	if remaining := time.Until(deadline); remaining <= 0 || remaining > 10*time.Minute {
		return invalid
	}
	ctx, cancel := context.WithDeadline(parent, deadline)
	defer cancel()
	cfg := a.enrollmentConfig(invite.Proof)
	endpoint, err := cfg.agentURL()
	if err != nil {
		return invalid
	}
	handshake, stop := context.WithTimeout(ctx, 8*time.Second)
	defer stop()
	control, response, err := websocket.Dial(handshake, endpoint, &websocket.DialOptions{
		HTTPClient: a.client, HTTPHeader: accessHeaders(cfg),
	})
	if response != nil && response.Body != nil {
		response.Body.Close()
	}
	if err != nil {
		return invalid
	}
	defer control.CloseNow()
	control.SetReadLimit(16384)
	_, raw, err := control.Read(handshake)
	var ready relayMessage
	if err != nil || json.Unmarshal(raw, &ready) != nil || ready.Type != "ready" || ready.Channel != cfg.Channel ||
		ready.ProxyPath != "/r/"+cfg.Channel+"/"+cfg.ClientToken {
		return invalid
	}
	stop()
	if err := json.NewEncoder(output).Encode(map[string]string{"relay": cfg.clientURL(ready.ProxyPath)}); err != nil {
		return err
	}
	session := newSession(ctx, cfg, a.client, control)
	defer session.close()
	return a.serveInvitation(session, invite)
}

func (a *agent) serveInvitation(s *session, invite invitation) error {
	for {
		_, raw, err := s.conn.Read(s.ctx)
		if err != nil {
			return err
		}
		var req relayMessage
		if json.Unmarshal(raw, &req) != nil {
			continue
		}
		switch req.Type {
		case "ping":
			if err := s.write(s.ctx, relayMessage{Type: "pong", TS: req.TS}); err != nil {
				return err
			}
		case "http_request":
			headers := filteredHeaders(req.Headers, safeRequestHeaders)
			if req.Method != http.MethodGet || req.Path != exchangePath || req.BodySize > 0 || req.BodySize < -1 ||
				headers.Get("CF-Access-Client-Id") != s.cfg.AccessID ||
				!hmac.Equal([]byte(headers.Get("CF-Access-Client-Secret")), []byte(invite.Proof)) {
				if err := s.sendHTTPError(req.RequestID, http.StatusForbidden, "forbidden"); err != nil {
					return err
				}
				continue
			}
			if time.Now().Unix() >= invite.Expires {
				return s.sendHTTPError(req.RequestID, http.StatusGone, "expired")
			}
			data, err := json.Marshal(map[string]string{
				"hub": invite.Hub, "fp": invite.FP, "channel": a.cfg.Channel, "client_token": a.cfg.ClientToken,
				"access_id": a.cfg.AccessID, "access_secret": a.cfg.AccessSecret,
			})
			if err != nil {
				return err
			}
			if err = s.write(s.ctx, relayMessage{Type: "http_response", RequestID: req.RequestID,
				Headers: map[string]string{"content-type": "application/json", "cache-control": "no-store"},
				Status:  http.StatusOK, BodySize: int64(len(data))}); err != nil {
				return err
			}
			// The first accepted request consumes this invitation, even on a failed write.
			return s.streamResponse(req.RequestID, bytes.NewReader(data), int64(len(data)))
		}
	}
}
