package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/coder/websocket"
)

var errStandbyExpired = errors.New("standby expired before handoff")

type handoff struct {
	conn *websocket.Conn
	id   string
	ack  chan struct{}
}

// The physical tunnel can expire while the public WebSockets, local Hub
// streams and HTTP request bodies are still in use. Renew only on opt-in
// peers. A failed standby dial leaves the current connection untouched.
func (s *session) renewLoop(a *agent, id string, interval time.Duration) {
	delay := interval
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-time.After(delay):
		}
		// The server allows a standby for 15 seconds. Include dialing and
		// waiting behind other writers in the budget for starting the marker.
		startBy := time.Now().Add(8 * time.Second)
		conn, ready, err := a.dialRelay(s.ctx, id)
		if err != nil {
			if s.ctx.Err() != nil {
				return
			}
			fmt.Fprintln(os.Stderr, "kimi-relay: standby unavailable, retaining active connection")
			delay = 8 * time.Second
			continue
		}
		next := &handoff{conn: conn, id: ready.HandoffID, ack: make(chan struct{})}
		if err := s.startHandoff(next, startBy); err != nil {
			_ = conn.CloseNow()
			if errors.Is(err, errStandbyExpired) {
				delay = 8 * time.Second
				continue
			}
			s.abort()
			return
		}
		// After the marker, a missing acknowledgment is ambiguous. Never replay
		// requests or fail back to an old writer that may already be retired.
		select {
		case <-s.ctx.Done():
			return
		// A preceding local WebSocket write may itself take 15 seconds.
		// Leave room to drain it before treating the acknowledgment as lost.
		case <-time.After(30 * time.Second):
			s.abort()
			return
		case <-next.ack:
			id = next.id
			delay = interval
			fmt.Fprintln(os.Stderr, "kimi-relay: renewed protocol=v2")
		}
	}
}

// Serialize the marker after all writes to the old socket. Later writes
// use the standby, whose receiver is paused until the marker arrives.
func (s *session) startHandoff(next *handoff, startBy time.Time) error {
	data, err := json.Marshal(relayMessage{Type: "handoff", HandoffID: next.id})
	if err != nil {
		return err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.ctx.Err() != nil || s.pending != nil {
		return errors.New("relay handoff cancelled")
	}
	if !time.Now().Before(startBy) {
		return errStandbyExpired
	}
	ctx, cancel := context.WithTimeout(s.ctx, 4*time.Second)
	defer cancel()
	if err := s.conn.Write(ctx, websocket.MessageText, data); err != nil {
		return err
	}
	s.pending = next
	return nil
}

// Only the serve loop changes the reader. Its last old-socket frame is
// the acknowledgment, so no new-socket data can overtake old data.
func (s *session) finishHandoff(id string) error {
	s.writeMu.Lock()
	next := s.pending
	if next == nil || next.id != id {
		s.writeMu.Unlock()
		return errors.New("unexpected relay handoff acknowledgment")
	}
	old := s.conn
	s.conn = next.conn
	s.pending = nil
	close(next.ack)
	s.writeMu.Unlock()
	_ = old.CloseNow()
	return nil
}
