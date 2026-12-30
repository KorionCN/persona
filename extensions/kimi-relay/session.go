package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
)

type session struct {
	v2     bool
	ctx    context.Context
	cancel context.CancelFunc
	cfg    Config
	client *http.Client
	conn   *websocket.Conn

	writeMu   sync.Mutex
	pending   *handoff
	closeOnce sync.Once

	requestsMu sync.Mutex
	requests   map[string]*requestState

	streamsMu sync.Mutex
	streams   map[string]*wsStream
}

type requestState struct {
	message relayMessage
	cancel  context.CancelFunc
	upload  *requestUpload
}

type requestUpload struct {
	mu       sync.Mutex
	writer   *io.PipeWriter
	received int64
	done     bool
}

type wsStream struct {
	conn     *websocket.Conn
	incoming *incomingWSMessage
}

type incomingWSMessage struct {
	id       string
	encoding string
	body     []byte
}

func newSession(parent context.Context, cfg Config, client *http.Client, conn *websocket.Conn) *session {
	ctx, cancel := context.WithCancel(parent)
	conn.SetReadLimit(maxControlFrame)
	return &session{ctx: ctx, cancel: cancel, cfg: cfg, client: client, conn: conn,
		requests: make(map[string]*requestState), streams: make(map[string]*wsStream)}
}

func (s *session) serve() error {
	for {
		kind, raw, err := s.conn.Read(s.ctx)
		if err != nil {
			return errors.New("relay control connection closed")
		}
		message, err := decodeFrame(s.v2, kind, raw)
		if err != nil {
			return err
		}
		switch message.Type {
		case "handoff_ack":
			if err := s.finishHandoff(message.HandoffID); err != nil {
				return err
			}
		case "ping":
			if err := s.write(s.ctx, relayMessage{Type: "pong", TS: message.TS}); err != nil {
				return err
			}
		case "http_request":
			s.handleHTTPRequest(message)
		case "http_body":
			s.handleHTTPBody(message)
		case "ws_open":
			s.handleWSOpen(message)
		case "ws_message":
			s.handleWSMessage(message)
		case "ws_close":
			s.dropWS(message.StreamID, 0, "", false)
		}
	}
}

func (s *session) write(parent context.Context, message relayMessage) error {
	var raw []byte
	var err error
	if message.Type == "http_response" && message.BodySize == 0 {
		// A zero length is required on response heads even when there are no chunks.
		raw, err = json.Marshal(struct {
			relayMessage
			Size int64 `json:"body_size"`
		}{relayMessage: message})
	} else {
		raw, err = json.Marshal(message)
	}
	if err != nil || len(raw) > maxControlFrame {
		return errors.New("relay control message is too large")
	}
	return s.writeFrame(parent, websocket.MessageText, raw)
}

func (s *session) writeChunk(message relayMessage, data []byte) error {
	if !s.v2 {
		message.Data = base64.StdEncoding.EncodeToString(data)
		return s.write(s.ctx, message)
	}
	raw, err := encodeChunk(message, data)
	if err != nil {
		return err
	}
	return s.writeFrame(s.ctx, websocket.MessageBinary, raw)
}

func (s *session) writeFrame(parent context.Context, kind websocket.MessageType, raw []byte) error {
	ctx, cancel := context.WithTimeout(parent, 15*time.Second)
	defer cancel()
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	writer := s.conn
	if s.pending != nil {
		writer = s.pending.conn
	}
	if err := writer.Write(ctx, kind, raw); err != nil {
		return errors.New("relay control write failed")
	}
	return nil
}

func (s *session) abort() {
	s.cancel()
	s.writeMu.Lock()
	conn, pending := s.conn, s.pending
	s.writeMu.Unlock()
	_ = conn.CloseNow()
	if pending != nil {
		_ = pending.conn.CloseNow()
	}
}

func (s *session) close() {
	s.closeOnce.Do(func() {
		s.cancel()
		s.requestsMu.Lock()
		requests := make([]*requestState, 0, len(s.requests))
		for _, request := range s.requests {
			requests = append(requests, request)
		}
		s.requests = make(map[string]*requestState)
		s.requestsMu.Unlock()
		for _, request := range requests {
			request.cancel()
			if request.upload != nil {
				request.upload.close()
			}
		}
		s.streamsMu.Lock()
		streams := make([]*websocket.Conn, 0, len(s.streams))
		for _, stream := range s.streams {
			if stream.conn != nil {
				streams = append(streams, stream.conn)
			}
		}
		s.streams = make(map[string]*wsStream)
		s.streamsMu.Unlock()
		for _, conn := range streams {
			_ = conn.CloseNow()
		}
		s.abort()
	})
}

func (s *session) handleHTTPRequest(message relayMessage) {
	if !validID(message.RequestID) {
		return
	}
	if !allowedMethods[message.Method] || !validAPIPath(message.Path, false) {
		_ = s.sendHTTPError(message.RequestID, http.StatusNotFound, "not_found")
		return
	}
	if message.BodySize < -1 || message.BodySize > maxRequestBody {
		_ = s.sendHTTPError(message.RequestID, http.StatusRequestEntityTooLarge, "too_large")
		return
	}
	s.requestsMu.Lock()
	if len(s.requests) >= maxHTTPRequests || s.requests[message.RequestID] != nil {
		s.requestsMu.Unlock()
		_ = s.sendHTTPError(message.RequestID, http.StatusServiceUnavailable, "request_capacity")
		return
	}
	ctx, cancel := context.WithCancel(s.ctx)
	state := &requestState{message: message, cancel: cancel}
	var body io.Reader = http.NoBody
	if message.BodySize != 0 {
		reader, writer := io.Pipe()
		state.upload = &requestUpload{writer: writer}
		body = reader
	}
	s.requests[message.RequestID] = state
	s.requestsMu.Unlock()
	go s.runHTTP(ctx, state, body)
}

func (s *session) handleHTTPBody(message relayMessage) {
	s.requestsMu.Lock()
	state := s.requests[message.RequestID]
	s.requestsMu.Unlock()
	if state == nil || state.upload == nil {
		return
	}
	chunk, err := message.chunk()
	if message.Aborted || err != nil || len(chunk) > bodyChunk || (len(chunk) == 0 && !message.Final) {
		s.failRequest(state)
		return
	}
	if err := state.upload.write(chunk, message.Final, state.message.BodySize); err != nil {
		// net/http closes the upload when the server answers before consuming it.
		// Keep the request alive so that response can be relayed to the client.
		if !errors.Is(err, io.ErrClosedPipe) {
			s.failRequest(state)
		}
	}
}

func (u *requestUpload) write(chunk []byte, final bool, declared int64) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.done || u.received+int64(len(chunk)) > maxRequestBody ||
		(declared >= 0 && u.received+int64(len(chunk)) > declared) {
		return errors.New("invalid request body sequence")
	}
	if _, err := u.writer.Write(chunk); err != nil {
		return err
	}
	u.received += int64(len(chunk))
	if final {
		if declared >= 0 && u.received != declared {
			return errors.New("incomplete request body")
		}
		u.done = true
		_ = u.writer.Close()
	}
	return nil
}

func (u *requestUpload) close() {
	u.mu.Lock()
	u.done = true
	_ = u.writer.CloseWithError(errors.New("request cancelled"))
	u.mu.Unlock()
}

func (s *session) failRequest(state *requestState) {
	state.cancel()
	if state.upload != nil {
		state.upload.close()
	}
	s.requestsMu.Lock()
	if s.requests[state.message.RequestID] == state {
		delete(s.requests, state.message.RequestID)
	}
	s.requestsMu.Unlock()
}

func (s *session) runHTTP(ctx context.Context, state *requestState, body io.Reader) {
	defer s.failRequest(state)
	message := state.message
	target, err := localURL(s.cfg.TargetURL, message.Path, false)
	if err != nil {
		_ = s.sendHTTPError(message.RequestID, http.StatusNotFound, "not_found")
		return
	}
	request, err := http.NewRequestWithContext(ctx, message.Method, target, body)
	if err != nil {
		_ = s.sendHTTPError(message.RequestID, http.StatusBadGateway, "local_hub_unavailable")
		return
	}
	request.ContentLength = message.BodySize
	request.Header = filteredHeaders(message.Headers, safeRequestHeaders)
	request.Header.Set("X-Forwarded-Proto", "https")
	request.Header.Set("Accept-Encoding", "identity")
	response, err := s.client.Do(request)
	if err != nil {
		if s.ctx.Err() == nil {
			_ = s.sendHTTPError(message.RequestID, http.StatusBadGateway, "local_hub_unavailable")
		}
		return
	}
	defer response.Body.Close()
	if response.ContentLength > maxResponseBody {
		_ = s.sendHTTPError(message.RequestID, http.StatusBadGateway, "local_response_too_large")
		return
	}
	headers := make(map[string]string)
	for name, values := range response.Header {
		lower := strings.ToLower(name)
		if safeResponseHeaders[lower] && len(values) > 0 {
			headers[lower] = values[0]
		}
	}
	if err := s.write(s.ctx, relayMessage{Type: "http_response", RequestID: message.RequestID,
		Status: response.StatusCode, Headers: headers, BodySize: response.ContentLength}); err != nil {
		return
	}
	if response.ContentLength == 0 {
		return
	}
	if err := s.streamResponse(message.RequestID, response.Body, response.ContentLength); err != nil {
		if s.ctx.Err() == nil {
			s.abort()
		}
	}
}

func (s *session) streamResponse(requestID string, body io.Reader, contentLength int64) error {
	buffer := make([]byte, bodyChunk)
	var total int64
	finished := false
	for {
		n, err := body.Read(buffer)
		if n > 0 {
			total += int64(n)
			if total > maxResponseBody {
				return errors.New("local response exceeds limit")
			}
			finished = contentLength >= 0 && total == contentLength
			if writeErr := s.writeChunk(relayMessage{Type: "http_body", RequestID: requestID,
				Final: finished}, buffer[:n]); writeErr != nil {
				return writeErr
			}
		}
		if err == io.EOF {
			if finished {
				return nil
			}
			return s.writeChunk(relayMessage{Type: "http_body", RequestID: requestID, Final: true}, nil)
		}
		if err != nil {
			return errors.New("local response failed")
		}
	}
}

func (s *session) sendHTTPError(requestID string, status int, code string) error {
	if !validID(requestID) {
		return nil
	}
	payload := []byte(`{"error":` + strconvQuote(code) + `}`)
	if err := s.write(s.ctx, relayMessage{Type: "http_response", RequestID: requestID, Status: status,
		Headers:  map[string]string{"Content-Type": "application/json", "Cache-Control": "no-store"},
		BodySize: int64(len(payload))}); err != nil {
		return err
	}
	return s.writeChunk(relayMessage{Type: "http_body", RequestID: requestID,
		Final: true}, payload)
}

func strconvQuote(value string) string {
	encoded, _ := json.Marshal(value)
	return string(encoded)
}

func (s *session) handleWSOpen(message relayMessage) {
	if !validID(message.StreamID) {
		return
	}
	if !validAPIPath(message.Path, true) {
		fmt.Fprintln(os.Stderr, "kimi-relay: refused a non-Persona logical WebSocket path")
		_ = s.write(s.ctx, relayMessage{Type: "ws_open_result", StreamID: message.StreamID, OK: false, Status: http.StatusNotFound})
		return
	}
	s.streamsMu.Lock()
	if len(s.streams) >= maxWSStreams || s.streams[message.StreamID] != nil {
		s.streamsMu.Unlock()
		_ = s.write(s.ctx, relayMessage{Type: "ws_open_result", StreamID: message.StreamID, OK: false, Status: http.StatusServiceUnavailable})
		return
	}
	stream := &wsStream{}
	s.streams[message.StreamID] = stream
	s.streamsMu.Unlock()
	go s.openLocalWS(message, stream)
}

func (s *session) openLocalWS(message relayMessage, stream *wsStream) {
	target, err := localURL(s.cfg.TargetURL, message.Path, true)
	if err != nil {
		_ = s.write(s.ctx, relayMessage{Type: "ws_open_result", StreamID: message.StreamID, OK: false, Status: http.StatusNotFound})
		s.dropWS(message.StreamID, 0, "", false)
		return
	}
	headers := filteredHeaders(message.Headers, safeWSHeaders)
	headers.Set("X-Forwarded-Proto", "https")
	var subprotocols []string
	for _, value := range strings.Split(headers.Get("Sec-WebSocket-Protocol"), ",") {
		if protocol := strings.TrimSpace(value); protocol != "" && len(protocol) <= 100 && len(subprotocols) < 8 {
			subprotocols = append(subprotocols, protocol)
		}
	}
	headers.Del("Sec-WebSocket-Protocol")
	dialCtx, cancel := context.WithTimeout(s.ctx, 15*time.Second)
	conn, response, err := websocket.Dial(dialCtx, target, &websocket.DialOptions{
		HTTPClient: s.client, HTTPHeader: headers, Subprotocols: subprotocols,
	})
	cancel()
	status := http.StatusBadGateway
	if response != nil {
		status = response.StatusCode
		if response.Body != nil {
			_ = response.Body.Close()
		}
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "kimi-relay: local WebSocket handshake failed (HTTP %d)\n", status)
		_ = s.write(s.ctx, relayMessage{Type: "ws_open_result", StreamID: message.StreamID, OK: false, Status: status})
		s.dropWS(message.StreamID, 0, "", false)
		return
	}
	conn.SetReadLimit(maxWSMessage)
	s.streamsMu.Lock()
	if s.ctx.Err() != nil || s.streams[message.StreamID] != stream {
		s.streamsMu.Unlock()
		_ = conn.CloseNow()
		return
	}
	stream.conn = conn
	s.streamsMu.Unlock()
	if err := s.write(s.ctx, relayMessage{Type: "ws_open_result", StreamID: message.StreamID, OK: true,
		Status: http.StatusSwitchingProtocols, Protocol: conn.Subprotocol()}); err != nil {
		s.dropWS(message.StreamID, 0, "", false)
		return
	}
	go s.readLocalWS(message.StreamID, conn)
}

func (s *session) readLocalWS(streamID string, conn *websocket.Conn) {
	code, reason := websocket.StatusNormalClosure, ""
	for {
		kind, payload, err := conn.Read(s.ctx)
		if err != nil {
			if status := websocket.CloseStatus(err); status != -1 {
				code = status
			} else if s.ctx.Err() == nil {
				code = websocket.StatusInternalError
				reason = "local_stream_closed"
			}
			break
		}
		encoding := "binary"
		if kind == websocket.MessageText {
			encoding = "text"
		}
		if err := s.sendWSMessage(streamID, encoding, payload); err != nil {
			break
		}
	}
	_ = conn.CloseNow()
	s.dropWS(streamID, code, reason, true)
}

func (s *session) sendWSMessage(streamID, encoding string, payload []byte) error {
	if len(payload) > maxWSMessage {
		return errors.New("local WebSocket message exceeds limit")
	}
	id, err := randomMessageID()
	if err != nil {
		return err
	}
	if len(payload) == 0 {
		return s.writeChunk(relayMessage{Type: "ws_message", StreamID: streamID, MessageID: id,
			Encoding: encoding, Final: true}, nil)
	}
	for offset := 0; offset < len(payload); offset += bodyChunk {
		end := min(offset+bodyChunk, len(payload))
		if err := s.writeChunk(relayMessage{Type: "ws_message", StreamID: streamID, MessageID: id,
			Encoding: encoding, Final: end == len(payload)}, payload[offset:end]); err != nil {
			return err
		}
	}
	return nil
}

func randomMessageID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", errors.New("cannot create message ID")
	}
	return hex.EncodeToString(raw[:]), nil
}

func (s *session) handleWSMessage(message relayMessage) {
	s.streamsMu.Lock()
	stream := s.streams[message.StreamID]
	s.streamsMu.Unlock()
	if stream == nil || stream.conn == nil {
		return
	}
	incoming := stream.incoming
	if incoming == nil {
		if !validID(message.MessageID) || (message.Encoding != "text" && message.Encoding != "binary") {
			return
		}
		incoming = &incomingWSMessage{id: message.MessageID, encoding: message.Encoding}
		stream.incoming = incoming
	}
	if incoming.id != message.MessageID || incoming.encoding != message.Encoding {
		return
	}
	chunk, err := message.chunk()
	if err != nil || len(chunk) > bodyChunk || len(incoming.body)+len(chunk) > maxWSMessage {
		s.dropWS(message.StreamID, websocket.StatusMessageTooBig, "invalid_message", true)
		return
	}
	incoming.body = append(incoming.body, chunk...)
	if !message.Final {
		return
	}
	stream.incoming = nil
	if incoming.encoding == "text" && !utf8.Valid(incoming.body) {
		s.dropWS(message.StreamID, websocket.StatusInvalidFramePayloadData, "invalid_text", true)
		return
	}
	kind := websocket.MessageBinary
	if incoming.encoding == "text" {
		kind = websocket.MessageText
	}
	ctx, cancel := context.WithTimeout(s.ctx, 15*time.Second)
	defer cancel()
	if connErr := stream.conn.Write(ctx, kind, incoming.body); connErr != nil {
		s.dropWS(message.StreamID, websocket.StatusInternalError, "local_stream_closed", true)
	}
}

func (s *session) dropWS(streamID string, code websocket.StatusCode, reason string, notify bool) {
	s.streamsMu.Lock()
	stream := s.streams[streamID]
	delete(s.streams, streamID)
	s.streamsMu.Unlock()
	if stream == nil {
		return
	}
	if stream.conn != nil {
		if code > 0 {
			_ = stream.conn.Close(code, reason)
		} else {
			_ = stream.conn.CloseNow()
		}
	}
	if notify && s.ctx.Err() == nil {
		_ = s.write(s.ctx, relayMessage{Type: "ws_close", StreamID: streamID, Code: int(code), Reason: reason})
	}
}
