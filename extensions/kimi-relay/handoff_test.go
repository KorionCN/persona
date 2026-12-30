package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestHandoffMaintainsInFlightRequest(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	cfg := testConfig()
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil || !bytes.Equal(data, []byte("ab")) {
			t.Error("upload split across sockets was corrupted")
		}
		w.Write(data)
	}))
	defer hub.Close()
	type dial struct {
		conn        *websocket.Conn
		path, offer string
	}
	incoming := make(chan dial, 4)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("CF-Access-Client-Secret") != cfg.AccessSecret ||
			r.Header.Get("X-Persona-Relay-Protocol") != "2" {
			t.Error("missing authenticated V2 handshake")
		}
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		incoming <- dial{c, r.URL.Path, r.Header.Get("X-Persona-Relay-Handoff")}
	}))
	defer server.Close()
	cfg.BackendURL, cfg.TargetURL = server.URL, hub.URL
	a := &agent{cfg: cfg, client: server.Client()}
	done := make(chan error, 1)
	go func() {
		c, ready, err := a.dialRelay(ctx, "")
		if err != nil {
			done <- err
			return
		}
		s := newSession(ctx, cfg, a.client, c)
		defer s.close()
		s.v2 = true
		go s.renewLoop(a, ready.HandoffID, 250*time.Millisecond)
		done <- s.serve()
	}()
	accept := func(path, id, next string) *websocket.Conn {
		t.Helper()
		select {
		case d := <-incoming:
			t.Cleanup(func() { d.conn.CloseNow() })
			if d.path != path || d.offer != id {
				t.Error("wrong renewal path or handoff ID")
			}
			writeRelay(t, d.conn, relayMessage{Type: "ready", RelayProtocol: 2, Channel: cfg.Channel,
				ProxyPath: "/r/" + cfg.Channel + "/" + cfg.ClientToken, HandoffID: next})
			return d.conn
		case err := <-done:
			t.Fatal(err)
		case <-ctx.Done():
			t.Fatal("dial timed out")
		}
		return nil
	}
	first := accept("/relay/agent", "1", "a")
	writeRelay(t, first, relayMessage{Type: "http_request", Method: "POST", Path: "/api/v1/echo", BodySize: 2, RequestID: "r"})
	chunk := func(c *websocket.Conn, v byte, last bool) {
		t.Helper()
		raw, err := encodeChunk(relayMessage{Type: "http_body", RequestID: "r", Final: last}, []byte{v})
		if err != nil {
			t.Fatal(err)
		}
		if err = c.Write(ctx, websocket.MessageBinary, raw); err != nil {
			t.Fatal(err)
		}
	}
	chunk(first, 'a', false)
	next := accept("/relay/agent/renew", "a", "b")
	if m := readRelay(t, first); m.Type != "handoff" || m.HandoffID != "b" {
		t.Fatal("missing switch marker")
	}
	// Inbound messages sent before the acknowledgment must still be read
	// from the first socket. Their replies already belong to the second.
	writeRelay(t, first, relayMessage{Type: "ping"})
	if m := readRelay(t, next); m.Type != "pong" {
		t.Fatal("new writer not selected")
	}
	writeRelay(t, first, relayMessage{Type: "handoff_ack", HandoffID: "b"})
	chunk(next, 'b', true)
	if head := readRelay(t, next); head.Type != "http_response" || head.Status != 200 || head.RequestID != "r" {
		t.Fatal("lost request")
	}
	kind, data, err := next.Read(ctx)
	if err != nil || kind != websocket.MessageBinary {
		t.Fatal("missing binary response")
	}
	body, err := decodeChunk(data)
	if err != nil || !body.Final || string(body.payload) != "ab" {
		t.Fatal("wrong response after handoff")
	}
	// A second rotation must bind the latest ID. An ambiguous acknowledgment
	// may never trigger a retry of the old request.
	_ = accept("/relay/agent/renew", "b", "c")
	if m := readRelay(t, next); m.Type != "handoff" || m.HandoffID != "c" {
		t.Fatal("second rotation failed")
	}
	writeRelay(t, next, relayMessage{Type: "handoff_ack", HandoffID: "stale"})
	select {
	case err := <-done:
		if err == nil || err.Error() != "unexpected relay handoff acknowledgment" {
			t.Fatal("accepted stale acknowledgment")
		}
	case <-ctx.Done():
		t.Fatal("session did not terminate")
	}
}

func TestFailedRenewalKeepsActiveSocket(t *testing.T) {
	fixture := newSessionFixture(t, http.NotFoundHandler())
	dialed := make(chan struct{}, 1)
	reject := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		dialed <- struct{}{}
	}))
	defer reject.Close()
	cfg := testConfig()
	cfg.BackendURL = reject.URL
	a := &agent{cfg: cfg, client: reject.Client()}
	go fixture.session.renewLoop(a, "old", time.Millisecond)
	select {
	case <-dialed:
	case <-time.After(2 * time.Second):
		t.Fatal("no standby dial")
	}
	writeRelay(t, fixture.relay, relayMessage{Type: "ping"})
	if readRelay(t, fixture.relay).Type != "pong" {
		t.Fatal("active socket was lost")
	}
}

func TestExpiredStandbyCannotInterruptOldSocket(t *testing.T) {
	f := newSessionFixture(t, http.NotFoundHandler())
	if err := f.session.startHandoff(&handoff{id: "next"}, time.Now().Add(-time.Second)); err != errStandbyExpired {
		t.Fatalf("expected stale preparation to be ignored, got %v", err)
	}
	writeRelay(t, f.relay, relayMessage{Type: "ping"})
	if readRelay(t, f.relay).Type != "pong" {
		t.Fatal("marker sent on a stale standby")
	}
}
