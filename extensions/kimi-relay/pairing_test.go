package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"github.com/coder/websocket"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestInvitationIsSingleUseAndIsolated(t *testing.T) {
	a, _ := newAgent(testConfig())
	proof := strings.Repeat("f", 64)
	temp := a.enrollmentConfig(proof)
	if temp.Channel == a.cfg.Channel || temp.AgentToken == a.cfg.AgentToken || temp.ClientToken == a.cfg.ClientToken {
		t.Fatal("shared channel credentials")
	}
	accepted := make(chan *websocket.Conn, 1)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("CF-Access-Client-Secret") != proof || r.URL.Query().Get("channel") != temp.Channel {
			t.Error("unexpected channel registration")
		}
		conn, err := websocket.Accept(w, r, nil)
		if err == nil {
			accepted <- conn
		}
	}))
	defer server.Close()
	a.cfg.BackendURL = server.URL
	a.client = server.Client()
	expiry := time.Now().Unix() + 20
	input := fmt.Sprintf(`{"hub":"test","fp":"%s","proof":"%s","expires":%d}`, strings.Repeat("A", 43), proof, expiry)
	output := new(strings.Builder)
	done := make(chan error, 1)
	go func() { done <- a.pair(context.Background(), strings.NewReader(input), output) }()
	var conn *websocket.Conn
	select {
	case conn = <-accepted:
	case err := <-done:
		t.Fatalf("registration: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timeout")
	}
	defer conn.CloseNow()
	path := "/r/" + temp.Channel + "/" + temp.ClientToken
	writeRelay(t, conn, relayMessage{Type: "ready", Channel: temp.Channel, ProxyPath: path})
	request := relayMessage{Type: "http_request", RequestID: "one", Method: "GET", BodySize: -1, Path: exchangePath}
	writeRelay(t, conn, request)
	if readRelay(t, conn).Status != 403 || !readRelay(t, conn).Final {
		t.Fatal("missing proof accepted")
	}
	request.Headers = map[string]string{"cf-access-client-id": temp.AccessID, "cf-access-client-secret": proof}
	request.Path = "/api/v1/machines"
	writeRelay(t, conn, request)
	if readRelay(t, conn).Status != 403 || !readRelay(t, conn).Final {
		t.Fatal("unexpected proxy")
	}
	request.Path = exchangePath
	writeRelay(t, conn, request)
	reply := readRelay(t, conn)
	if reply.Status != 200 || reply.Headers["cache-control"] != "no-store" {
		t.Fatal("redemption failed")
	}
	data, err := base64.StdEncoding.DecodeString(readRelay(t, conn).Data)
	var bundle map[string]string
	if err != nil || json.Unmarshal(data, &bundle) != nil || bundle["access_secret"] != a.cfg.AccessSecret || bundle["channel"] != a.cfg.Channel || strings.Contains(string(data), a.cfg.AgentToken) {
		t.Fatal("wrong bundle")
	}
	if err = <-done; err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), path) || strings.Contains(output.String(), a.cfg.AccessSecret) || strings.Contains(output.String(), proof) {
		t.Fatal("unsafe invitation")
	}
	if a.pair(context.Background(), strings.NewReader(strings.Replace(input, fmt.Sprint(expiry), "0", 1)), io.Discard) == nil {
		t.Fatal("expired invite accepted")
	}
}
