package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"

	"github.com/coder/websocket"
)

const (
	protocolV2      = 2
	chunkHeaderSize = 5
	httpChunk       = 1
	wsChunk         = 2
	flagFinal       = 1
	flagBinary      = 2
	flagAborted     = 4
)

var errFrame = errors.New("invalid relay frame")

func validChunkID(id string) bool {
	if len(id) == 0 || len(id) > 100 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// Each V2 data frame starts with version, kind, flags and two ID lengths.
// All five fields are single bytes. The WebSocket boundary delimits the payload.
func encodeChunk(m relayMessage, payload []byte) ([]byte, error) {
	if len(payload) > bodyChunk || (len(payload) == 0 && !m.Final) {
		return nil, errFrame
	}
	var kind, flags byte
	var id, mid string
	if m.Final {
		flags = flagFinal
	}
	switch m.Type {
	case "http_body":
		kind, id = httpChunk, m.RequestID
	case "ws_message":
		kind, id, mid = wsChunk, m.StreamID, m.MessageID
		if !validChunkID(mid) {
			return nil, errFrame
		}
		switch m.Encoding {
		case "binary":
			flags |= flagBinary
		case "text":
		default:
			return nil, errFrame
		}
	default:
		return nil, errFrame
	}
	if !validChunkID(id) {
		return nil, errFrame
	}
	frame := make([]byte, 0, chunkHeaderSize+len(id)+len(mid)+len(payload))
	frame = append(frame, protocolV2, kind, flags, byte(len(id)), byte(len(mid)))
	frame = append(frame, id...)
	frame = append(frame, mid...)
	return append(frame, payload...), nil
}

func decodeChunk(raw []byte) (relayMessage, error) {
	if len(raw) < chunkHeaderSize || raw[0] != protocolV2 {
		return relayMessage{}, errFrame
	}
	flags := raw[2]
	end := chunkHeaderSize + int(raw[3])
	start := end + int(raw[4])
	if start > len(raw) || len(raw)-start > bodyChunk || (len(raw) == start && flags&flagFinal == 0) {
		return relayMessage{}, errFrame
	}
	id := string(raw[chunkHeaderSize:end])
	if !validChunkID(id) {
		return relayMessage{}, errFrame
	}
	m := relayMessage{Final: flags&flagFinal != 0, payload: raw[start:]}
	switch raw[1] {
	case httpChunk:
		if end != start || flags & ^byte(flagFinal|flagAborted) != 0 {
			return relayMessage{}, errFrame
		}
		m.Type, m.RequestID, m.Aborted = "http_body", id, flags&flagAborted != 0
		if m.Aborted && (!m.Final || len(m.payload) != 0) {
			return relayMessage{}, errFrame
		}
	case wsChunk:
		mid := string(raw[end:start])
		if !validChunkID(mid) || flags & ^byte(flagFinal|flagBinary) != 0 {
			return relayMessage{}, errFrame
		}
		m.Type, m.StreamID, m.MessageID, m.Encoding = "ws_message", id, mid, "text"
		if flags&flagBinary != 0 {
			m.Encoding = "binary"
		}
	default:
		return relayMessage{}, errFrame
	}
	return m, nil
}

func decodeFrame(v2 bool, kind websocket.MessageType, raw []byte) (relayMessage, error) {
	if v2 && kind == websocket.MessageBinary {
		return decodeChunk(raw)
	}
	var m relayMessage
	if kind != websocket.MessageText || json.Unmarshal(raw, &m) != nil ||
		(v2 && (m.Type == "http_body" || m.Type == "ws_message")) {
		return relayMessage{}, errFrame
	}
	return m, nil
}

func (m relayMessage) chunk() ([]byte, error) {
	if m.payload != nil {
		return m.payload, nil
	}
	return base64.StdEncoding.Strict().DecodeString(m.Data)
}
