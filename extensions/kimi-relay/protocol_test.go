package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestV2WireVectors(t *testing.T) {
	for _, tc := range []struct {
		msg           relayMessage
		payload, wire []byte
	}{
		{relayMessage{Type: "http_body", RequestID: "a-b"}, []byte{0, 255}, []byte{2, 1, 0, 3, 0, 'a', '-', 'b', 0, 255}},
		{relayMessage{Type: "http_body", RequestID: "a", Final: true}, nil, []byte{2, 1, 1, 1, 0, 'a'}},
		{relayMessage{Type: "ws_message", StreamID: "S", MessageID: "0_", Encoding: "binary", Final: true}, []byte{255}, []byte{2, 2, 3, 1, 2, 'S', '0', '_', 255}},
		{relayMessage{Type: "ws_message", StreamID: "s", MessageID: "m", Encoding: "text", Final: true}, nil, []byte{2, 2, 1, 1, 1, 's', 'm'}},
	} {
		wire, err := encodeChunk(tc.msg, tc.payload)
		if err != nil || !bytes.Equal(wire, tc.wire) {
			t.Fatalf("encode: %x, %v", wire, err)
		}
		msg, err := decodeFrame(true, websocket.MessageBinary, wire)
		if err != nil || msg.Type != tc.msg.Type || msg.RequestID != tc.msg.RequestID || msg.StreamID != tc.msg.StreamID ||
			msg.MessageID != tc.msg.MessageID || msg.Final != tc.msg.Final || msg.Encoding != tc.msg.Encoding ||
			!bytes.Equal(msg.payload, tc.payload) || msg.payload == nil {
			t.Fatalf("decode: %+v, %v", msg, err)
		}
	}
	m, err := decodeChunk([]byte{2, 1, 5, 1, 0, 'a'})
	if err != nil || !m.Aborted || !m.Final {
		t.Fatal("missing upload cancellation")
	}
}

func TestV2FrameBoundaries(t *testing.T) {
	max := relayMessage{Type: "ws_message", StreamID: strings.Repeat("a", 100), MessageID: "b", Encoding: "text"}
	frame, err := encodeChunk(max, make([]byte, bodyChunk))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decodeChunk(frame); err != nil {
		t.Fatal(err)
	}
	if _, err := decodeFrame(false, websocket.MessageBinary, frame); err == nil {
		t.Fatal("V1 accepted binary")
	}
	if _, err := decodeFrame(true, websocket.MessageText, []byte(`{"type":"ws_message","data":"YQ=="}`)); err == nil {
		t.Fatal("V2 accepted V1 payload")
	}
	if _, err := encodeChunk(max, make([]byte, bodyChunk+1)); err == nil {
		t.Fatal("encoded oversized data")
	}
	for i, wire := range [][]byte{
		nil, {2, 1, 1, 1}, {1, 1, 1, 1, 0, 'a'}, {2, 0, 1, 1, 0, 'a'}, {2, 1, 1, 0, 0}, {2, 2, 1, 1, 0, 'a'},
		{2, 1, 1, 1, 1, 'a', 'b'}, {2, 1, 3, 1, 0, 'a'}, {2, 2, 5, 1, 1, 's', 'm'}, {2, 2, 9, 1, 1, 's', 'm'},
		{2, 1, 0, 1, 0, 'a'}, {2, 1, 4, 1, 0, 'a', 'x'}, {2, 1, 5, 1, 0, 'a', 'x'}, {2, 1, 1, 1, 0, 0xff},
		{2, 1, 1, 2, 0, 'x'}, {2, 2, 1, 1, 1, 'x', '/'}, append(frame, 1), append([]byte{2, 1, 1, 101, 0}, bytes.Repeat([]byte("a"), 101)...),
	} {
		if _, err := decodeChunk(wire); err == nil {
			t.Errorf("accepted malformed frame %d", i)
		}
	}
}

// Exercise the real agent handshake, HTTP upload and response through a TLS
// WebSocket peer. A legacy ready message must keep the entire session on V1.
func TestAgentProtocolNegotiation(t *testing.T) {
	for _, version := range []int{1, 2} {
		t.Run([]string{"", "legacy", "binary"}[version], func(t *testing.T) {
			cfg := testConfig()
			body := bytes.Repeat([]byte{0xff, 0x00, 0x80, 0x41}, bodyChunk/4+1)
			hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/empty" {
					w.WriteHeader(204)
					return
				}
				got, err := io.ReadAll(r.Body)
				if err != nil || !bytes.Equal(got, body) {
					t.Error("upload mismatch")
				}
				w.Write(got)
			}))
			defer hub.Close()
			accepted := make(chan *websocket.Conn, 1)
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("X-Persona-Relay-Protocol") != "2" || r.Header.Get("CF-Access-Client-Id") != cfg.AccessID {
					t.Error("missing offer or authentication")
				}
				c, err := websocket.Accept(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				accepted <- c
			}))
			defer server.Close()
			cfg.TargetURL, cfg.BackendURL = hub.URL, server.URL
			a := agent{cfg: cfg, client: server.Client()}
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- a.runOnce(ctx) }()
			var conn *websocket.Conn
			select {
			case conn = <-accepted:
			case err := <-done:
				t.Fatal(err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			defer conn.CloseNow()
			conn.SetReadLimit(maxControlFrame)
			ready := relayMessage{Type: "ready", Channel: cfg.Channel, ProxyPath: "/r/" + cfg.Channel + "/" + cfg.ClientToken}
			if version == 2 {
				ready.RelayProtocol = 2
			}
			writeRelay(t, conn, ready)
			writeRelay(t, conn, relayMessage{Type: "http_request", Path: "/api/v1/echo", Method: "POST", RequestID: "r", BodySize: int64(len(body))})
			for off := 0; off < len(body); off += bodyChunk {
				end := min(off+bodyChunk, len(body))
				msg := relayMessage{Type: "http_body", RequestID: "r", Final: end == len(body)}
				if version == 1 {
					msg.Data = base64.StdEncoding.EncodeToString(body[off:end])
					writeRelay(t, conn, msg)
				} else {
					frame, err := encodeChunk(msg, body[off:end])
					if err != nil {
						t.Fatal(err)
					}
					if err = conn.Write(ctx, websocket.MessageBinary, frame); err != nil {
						t.Fatal(err)
					}
				}
			}
			if head := readRelay(t, conn); head.Type != "http_response" || head.Status != 200 {
				t.Fatal("missing response head")
			}
			var got []byte
			for {
				kind, frame, err := conn.Read(ctx)
				if err != nil {
					t.Fatal(err)
				}
				m, err := decodeFrame(version == 2, kind, frame)
				if err != nil || m.Type != "http_body" || m.RequestID != "r" {
					t.Fatal("wrong framing")
				}
				payload, err := m.chunk()
				if err != nil {
					t.Fatal(err)
				}
				got = append(got, payload...)
				if m.Final {
					break
				}
			}
			if !bytes.Equal(got, body) {
				t.Fatal("response mismatch")
			}
			writeRelay(t, conn, relayMessage{Type: "http_request", Path: "/api/v1/empty", Method: "GET", RequestID: "empty"})
			kind, raw, err := conn.Read(ctx)
			var fields map[string]any
			if err != nil || kind != websocket.MessageText || json.Unmarshal(raw, &fields) != nil || fields["status"] != float64(204) || fields["body_size"] != float64(0) {
				t.Fatal("invalid empty response head")
			}
			writeRelay(t, conn, relayMessage{Type: "ping"})
			if pong := readRelay(t, conn); pong.Type != "pong" {
				t.Fatal("control frames must remain JSON")
			}
			conn.CloseNow()
			select {
			case <-done:
			case <-ctx.Done():
				t.Fatal("agent failed to stop")
			}
		})
	}
}
