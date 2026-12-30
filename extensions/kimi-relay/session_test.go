package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

type sessionFixture struct {
	session *session
	relay   *websocket.Conn
}

func newSessionFixture(t *testing.T, hub http.Handler) *sessionFixture {
	t.Helper()
	hubServer := httptest.NewServer(hub)
	t.Cleanup(hubServer.Close)
	return newSessionClientFixture(t, hubServer.URL, hubServer.Client())
}

func newSessionClientFixture(t *testing.T, targetURL string, client *http.Client) *sessionFixture {
	t.Helper()
	accepted := make(chan *websocket.Conn, 1)
	relayServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		accepted <- conn
	}))
	t.Cleanup(relayServer.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	relayClient, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(relayServer.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	relay := <-accepted
	relay.SetReadLimit(maxControlFrame)
	cfg := testConfig()
	cfg.TargetURL = targetURL
	session := newSession(context.Background(), cfg, client, relayClient)
	go func() { _ = session.serve() }()
	t.Cleanup(func() {
		session.close()
		_ = relay.CloseNow()
	})
	return &sessionFixture{session: session, relay: relay}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func writeRelay(t *testing.T, conn *websocket.Conn, message relayMessage) {
	t.Helper()
	raw, err := json.Marshal(message)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := conn.Write(ctx, websocket.MessageText, raw); err != nil {
		t.Fatal(err)
	}
}

func readRelay(t *testing.T, conn *websocket.Conn) relayMessage {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, raw, err := conn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var message relayMessage
	if err := json.Unmarshal(raw, &message); err != nil {
		t.Fatal(err)
	}
	return message
}

func TestEndpointDiscoveryUsesCurrentAuthenticatedHubReply(t *testing.T) {
	const path = "/api/v1/endpoints"
	fixture := newSessionFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != path || r.Header.Get("X-Persona-Client-Protocol") != "2" {
			t.Error("unexpected discovery request")
		}
		if r.Header.Get("Authorization") != "Bearer device" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"hub_id":"test-hub","tls_port":19443,"endpoints":[]}`)
	}))
	for _, authorized := range []bool{true, false} {
		headers := map[string]string{"X-Persona-Client-Protocol": "2"}
		want := http.StatusUnauthorized
		if authorized {
			headers["Authorization"] = "Bearer device"
			want = http.StatusOK
		}
		writeRelay(t, fixture.relay, relayMessage{Type: "http_request", RequestID: fmt.Sprintf("directory-%t", authorized),
			Method: http.MethodGet, Path: path, Headers: headers})
		if reply := readRelay(t, fixture.relay); reply.Type != "http_response" || reply.Status != want {
			t.Fatalf("discovery returned %s status %d, want %d", reply.Type, reply.Status, want)
		}
		var body strings.Builder
		for {
			chunk := readRelay(t, fixture.relay)
			data, err := base64.StdEncoding.DecodeString(chunk.Data)
			if err != nil || chunk.Type != "http_body" {
				t.Fatal("invalid discovery response")
			}
			body.Write(data)
			if chunk.Final {
				break
			}
		}
		if strings.Contains(body.String(), "test-hub") != authorized {
			t.Fatal("directory response did not reflect device authorization")
		}
	}
}

func TestHTTPStreamsFirstRequestAndResponseChunks(t *testing.T) {
	firstUpload := make(chan struct{})
	releaseUpload := make(chan struct{})
	firstResponse := make(chan struct{})
	releaseResponse := make(chan struct{})
	var onceUpload, onceResponse, uploadRelease, responseRelease sync.Once
	t.Cleanup(func() {
		uploadRelease.Do(func() { close(releaseUpload) })
		responseRelease.Do(func() { close(releaseResponse) })
	})
	hub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/conversations" || r.Method != http.MethodPost {
			t.Errorf("unexpected local request: %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer device" || r.Header.Get("CF-Access-Client-Id") != "relay-id" ||
			r.Header.Get("Cookie") != "" || r.Header.Get("X-Forwarded-Proto") != "https" {
			t.Errorf("request headers were not preserved safely")
		}
		buffer := make([]byte, bodyChunk)
		if _, err := io.ReadFull(r.Body, buffer); err != nil {
			t.Errorf("first request chunk: %v", err)
		}
		onceUpload.Do(func() { close(firstUpload) })
		<-releaseUpload
		if _, err := io.ReadFull(r.Body, buffer); err != nil {
			t.Errorf("second request chunk: %v", err)
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Set-Cookie", "private")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte("first"))
		w.(http.Flusher).Flush()
		onceResponse.Do(func() { close(firstResponse) })
		<-releaseResponse
		_, _ = w.Write([]byte("second"))
	})
	fixture := newSessionFixture(t, hub)
	request := relayMessage{Type: "http_request", RequestID: "request-stream", Method: http.MethodPost,
		Path: "/api/v1/conversations", BodySize: -1,
		Headers: map[string]string{"Authorization": "Bearer device", "CF-Access-Client-Id": "relay-id", "Cookie": "private"}}
	writeRelay(t, fixture.relay, request)
	chunk := strings.Repeat("x", bodyChunk)
	writeRelay(t, fixture.relay, relayMessage{Type: "http_body", RequestID: "request-stream",
		Data: base64.StdEncoding.EncodeToString([]byte(chunk)), Final: false})
	select {
	case <-firstUpload:
	case <-time.After(5 * time.Second):
		t.Fatal("agent buffered the complete upload")
	}
	uploadRelease.Do(func() { close(releaseUpload) })
	writeRelay(t, fixture.relay, relayMessage{Type: "http_body", RequestID: "request-stream",
		Data: base64.StdEncoding.EncodeToString([]byte(chunk)), Final: true})
	response := readRelay(t, fixture.relay)
	if response.Type != "http_response" || response.Status != http.StatusCreated || response.Headers["content-type"] != "application/octet-stream" {
		t.Fatalf("unexpected response header: %+v", response)
	}
	if _, present := response.Headers["set-cookie"]; present {
		t.Fatal("unsafe response header forwarded")
	}
	body := readRelay(t, fixture.relay)
	if body.Type != "http_body" {
		t.Fatalf("unexpected body message: %+v", body)
	}
	decoded, _ := base64.StdEncoding.DecodeString(body.Data)
	if string(decoded) != "first" || body.Final {
		t.Fatalf("first response chunk was not streamed: %q final=%v", decoded, body.Final)
	}
	select {
	case <-firstResponse:
	default:
		t.Fatal("local response was not written")
	}
	responseRelease.Do(func() { close(releaseResponse) })
	var payload = decoded
	for {
		part := readRelay(t, fixture.relay)
		decoded, _ := base64.StdEncoding.DecodeString(part.Data)
		payload = append(payload, decoded...)
		if part.Final {
			break
		}
	}
	if string(payload) != "firstsecond" {
		t.Fatalf("response changed: %q", payload)
	}
}

func TestHTTPEarlyResponseDoesNotCancelRequest(t *testing.T) {
	transport := roundTripperFunc(func(request *http.Request) (*http.Response, error) {
		// Simulate net/http abandoning an upload after an early authentication response.
		_ = request.Body.Close()
		select {
		case <-request.Context().Done():
			return nil, request.Context().Err()
		case <-time.After(100 * time.Millisecond):
		}
		payload := `{"error":"unauthorized"}`
		return &http.Response{StatusCode: http.StatusUnauthorized,
			Header: http.Header{"Content-Type": []string{"application/json"}},
			Body:   io.NopCloser(strings.NewReader(payload)), ContentLength: int64(len(payload)), Request: request}, nil
	})
	fixture := newSessionClientFixture(t, "http://127.0.0.1", &http.Client{Transport: transport})
	payload := strings.Repeat("x", bodyChunk)
	writeRelay(t, fixture.relay, relayMessage{Type: "http_request", RequestID: "early-response",
		Method: http.MethodPost, Path: "/api/v1/auth/tokens", BodySize: int64(len(payload))})
	writeRelay(t, fixture.relay, relayMessage{Type: "http_body", RequestID: "early-response",
		Data: base64.StdEncoding.EncodeToString([]byte(payload)), Final: true})
	response := readRelay(t, fixture.relay)
	if response.Type != "http_response" || response.Status != http.StatusUnauthorized {
		t.Fatalf("early local response was replaced: %+v", response)
	}
	body := readRelay(t, fixture.relay)
	decoded, _ := base64.StdEncoding.DecodeString(body.Data)
	if body.Type != "http_body" || string(decoded) != `{"error":"unauthorized"}` || !body.Final {
		t.Fatalf("unexpected early response body: %+v", body)
	}
}

func TestHTTPKnownLengthAllowsSeparateFinalFrame(t *testing.T) {
	payload := `{"name":"phone","kind":"phone"}`
	received := make(chan string, 1)
	fixture := newSessionFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
		}
		received <- string(body)
		_, _ = io.WriteString(w, "ok")
	}))
	writeRelay(t, fixture.relay, relayMessage{Type: "http_request", RequestID: "separate-final",
		Method: http.MethodPost, Path: "/api/v1/auth/tokens", BodySize: int64(len(payload))})
	writeRelay(t, fixture.relay, relayMessage{Type: "http_body", RequestID: "separate-final",
		Data: base64.StdEncoding.EncodeToString([]byte(payload)), Final: false})
	writeRelay(t, fixture.relay, relayMessage{Type: "http_body", RequestID: "separate-final",
		Data: "", Final: true})
	response := readRelay(t, fixture.relay)
	if response.Type != "http_response" || response.Status != http.StatusOK {
		t.Fatalf("separate final frame failed: %+v", response)
	}
	body := readRelay(t, fixture.relay)
	decoded, _ := base64.StdEncoding.DecodeString(body.Data)
	if string(decoded) != "ok" || !body.Final {
		t.Fatalf("unexpected response body: %+v", body)
	}
	select {
	case actual := <-received:
		if actual != payload {
			t.Fatalf("request body changed: %q", actual)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("local hub did not receive the request")
	}
}

func Test32HTTPRequestsCompleteOutOfOrder(t *testing.T) {
	hub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("id")
		time.Sleep(time.Duration(32-len(id)) * time.Millisecond)
		_, _ = io.WriteString(w, id)
	})
	fixture := newSessionFixture(t, hub)
	for i := 0; i < 32; i++ {
		id := fmt.Sprintf("request-%02d", i)
		writeRelay(t, fixture.relay, relayMessage{Type: "http_request", RequestID: id, Method: http.MethodGet,
			Path: "/api/v1/conversations?id=" + id})
	}
	bodies := make(map[string]string)
	completed := make(map[string]bool)
	for len(completed) < 32 {
		message := readRelay(t, fixture.relay)
		if message.Type == "http_response" && message.Status != http.StatusOK {
			t.Fatalf("request %s returned %d", message.RequestID, message.Status)
		}
		if message.Type != "http_body" {
			continue
		}
		chunk, _ := base64.StdEncoding.DecodeString(message.Data)
		bodies[message.RequestID] += string(chunk)
		if message.Final {
			completed[message.RequestID] = true
			if bodies[message.RequestID] != message.RequestID {
				t.Fatalf("crossed response: %q for %s", bodies[message.RequestID], message.RequestID)
			}
		}
	}
	if len(completed) != 32 {
		t.Fatalf("only %d requests completed", len(completed))
	}
}

func TestDeniedPathsAndLimitsFailBeforeHub(t *testing.T) {
	called := make(chan struct{}, 1)
	fixture := newSessionFixture(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called <- struct{}{} }))
	for _, test := range []struct {
		id, path string
		size     int64
		status   int
	}{{"admin", "/api/v1/admin/users", 0, 404}, {"large", "/api/v1/conversations", maxRequestBody + 1, 413}} {
		writeRelay(t, fixture.relay, relayMessage{Type: "http_request", RequestID: test.id, Method: http.MethodGet,
			Path: test.path, BodySize: test.size})
		response := readRelay(t, fixture.relay)
		if response.Status != test.status {
			t.Fatalf("%s returned %d, want %d", test.id, response.Status, test.status)
		}
		_ = readRelay(t, fixture.relay)
	}
	select {
	case <-called:
		t.Fatal("denied request reached local hub")
	default:
	}
}

func TestLogicalWebSocketRoundTripAndClose(t *testing.T) {
	localClosed := make(chan struct{})
	hub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/ws" || r.Header.Get("Authorization") != "Bearer device" || r.Header.Get("CF-Access-Client-Secret") != "relay-secret" {
			t.Errorf("WebSocket headers missing")
		}
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"persona"}})
		if err != nil {
			return
		}
		defer close(localClosed)
		defer conn.CloseNow()
		conn.SetReadLimit(maxWSMessage)
		kind, payload, err := conn.Read(r.Context())
		if err == nil {
			_ = conn.Write(r.Context(), kind, append([]byte("echo:"), payload...))
		}
	})
	fixture := newSessionFixture(t, hub)
	writeRelay(t, fixture.relay, relayMessage{Type: "ws_open", StreamID: "stream-1", Path: "/api/v1/ws",
		Headers: map[string]string{"Authorization": "Bearer device", "CF-Access-Client-Secret": "relay-secret", "Sec-WebSocket-Protocol": "persona"}})
	opened := readRelay(t, fixture.relay)
	if opened.Type != "ws_open_result" || !opened.OK || opened.Protocol != "persona" {
		t.Fatalf("local WebSocket did not open: %+v", opened)
	}
	payload := []byte("hello")
	writeRelay(t, fixture.relay, relayMessage{Type: "ws_message", StreamID: "stream-1", MessageID: "message-1",
		Encoding: "text", Data: base64.StdEncoding.EncodeToString(payload), Final: true})
	reply := readRelay(t, fixture.relay)
	if reply.Type != "ws_message" || reply.Encoding != "text" || !reply.Final {
		t.Fatalf("unexpected WebSocket reply: %+v", reply)
	}
	decoded, _ := base64.StdEncoding.DecodeString(reply.Data)
	if string(decoded) != "echo:hello" {
		t.Fatalf("unexpected echo: %q", decoded)
	}
	writeRelay(t, fixture.relay, relayMessage{Type: "ws_close", StreamID: "stream-1", Code: 1000})
	select {
	case <-localClosed:
	case <-time.After(5 * time.Second):
		t.Fatal("remote close did not close local WebSocket")
	}
}

func Test16ConcurrentLogicalWebSocketsStayIsolated(t *testing.T) {
	hub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		conn.SetReadLimit(maxWSMessage)
		kind, payload, err := conn.Read(r.Context())
		if err == nil {
			_ = conn.Write(r.Context(), kind, payload)
		}
	})
	fixture := newSessionFixture(t, hub)
	for i := 0; i < 16; i++ {
		writeRelay(t, fixture.relay, relayMessage{Type: "ws_open", StreamID: fmt.Sprintf("stream-%02d", i), Path: "/api/v1/ws"})
	}
	for i := 0; i < 16; i++ {
		opened := readRelay(t, fixture.relay)
		if opened.Type != "ws_open_result" || !opened.OK {
			t.Fatalf("stream %s did not open: %+v", opened.StreamID, opened)
		}
	}
	writeRelay(t, fixture.relay, relayMessage{Type: "ws_open", StreamID: "stream-overflow", Path: "/api/v1/ws"})
	if overflow := readRelay(t, fixture.relay); overflow.OK || overflow.Status != http.StatusServiceUnavailable {
		t.Fatalf("17th stream was not bounded: %+v", overflow)
	}
	payloads := make([][]byte, 16)
	for i := range payloads {
		payloads[i] = make([]byte, 100*1024)
		for j := range payloads[i] {
			payloads[i][j] = byte(i)
		}
		id := fmt.Sprintf("stream-%02d", i)
		writeRelay(t, fixture.relay, relayMessage{Type: "ws_message", StreamID: id, MessageID: "message-" + id,
			Encoding: "binary", Data: base64.StdEncoding.EncodeToString(payloads[i][:bodyChunk]), Final: false})
		writeRelay(t, fixture.relay, relayMessage{Type: "ws_message", StreamID: id, MessageID: "message-" + id,
			Encoding: "binary", Data: base64.StdEncoding.EncodeToString(payloads[i][bodyChunk:]), Final: true})
	}
	received := make(map[string][]byte)
	completed := make(map[string]bool)
	for len(completed) < 16 {
		message := readRelay(t, fixture.relay)
		if message.Type != "ws_message" {
			continue
		}
		chunk, _ := base64.StdEncoding.DecodeString(message.Data)
		received[message.StreamID] = append(received[message.StreamID], chunk...)
		if message.Final {
			completed[message.StreamID] = true
		}
	}
	for i, expected := range payloads {
		id := fmt.Sprintf("stream-%02d", i)
		if string(received[id]) != string(expected) {
			t.Fatalf("stream %s payload crossed or changed", id)
		}
	}
}

func TestUnknownLengthEmptyRequestCompletes(t *testing.T) {
	fixture := newSessionFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		payload, err := io.ReadAll(r.Body)
		if err != nil || len(payload) != 0 {
			t.Errorf("unknown-length empty body changed: %v %d", err, len(payload))
		}
		_, _ = io.WriteString(w, "ok")
	}))
	writeRelay(t, fixture.relay, relayMessage{Type: "http_request", RequestID: "empty-unknown",
		Method: http.MethodGet, Path: "/api/v1/machines", BodySize: -1})
	writeRelay(t, fixture.relay, relayMessage{Type: "http_body", RequestID: "empty-unknown", Data: "", Final: true})
	response := readRelay(t, fixture.relay)
	if response.Status != http.StatusOK {
		t.Fatalf("unknown-length empty request failed: %d", response.Status)
	}
	body := readRelay(t, fixture.relay)
	decoded, _ := base64.StdEncoding.DecodeString(body.Data)
	if string(decoded) != "ok" || !body.Final {
		t.Fatalf("unexpected empty-request response: %+v", body)
	}
}
