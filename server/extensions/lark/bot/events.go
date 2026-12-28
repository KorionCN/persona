package bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/nwverse/persona/sdk/go/wire"
)

const eventMessageReceive = "im.message.receive_v1"

// messageEnvelope is the subset of the Feishu schema 2.0 event envelope the bot reads.
type messageEvent struct {
	Header struct {
		EventID   string `json:"event_id"`
		EventType string `json:"event_type"`
		AppID     string `json:"app_id"`
	} `json:"header"`
	Event struct {
		Sender struct {
			SenderID struct {
				OpenID string `json:"open_id"`
			} `json:"sender_id"`
			SenderType string `json:"sender_type"`
		} `json:"sender"`
		Message struct {
			MessageID   string    `json:"message_id"`
			RootID      string    `json:"root_id"`
			ParentID    string    `json:"parent_id"`
			ThreadID    string    `json:"thread_id"`
			ChatID      string    `json:"chat_id"`
			ChatType    string    `json:"chat_type"`
			MessageType string    `json:"message_type"`
			Content     string    `json:"content"`
			Mentions    []mention `json:"mentions"`
		} `json:"message"`
	} `json:"event"`
}

type mention struct {
	Key  string `json:"key"`
	Name string `json:"name"`
	ID   struct {
		OpenID string `json:"open_id"`
	} `json:"id"`
}

// handlePayload decodes and verifies one assembled event frame, hands accepted messages to the host and
// returns nil for every event the bot deliberately ignores. A non-nil error means the host did not confirm
// receipt, so the connection answers the platform with a failure code and Feishu redelivers.
func (s *Service) handlePayload(ctx context.Context, payload []byte) ([]byte, error) {
	var env messageEvent
	if err := json.Unmarshal(payload, &env); err != nil {
		// A frame we cannot decode cannot become a message; redelivery would repeat the same bytes.
		s.cfg.logf("lark bot: unreadable event: %v", err)
		return nil, nil
	}
	if env.Header.EventType == cardActionTrigger {
		return s.handleCardAction(ctx, payload)
	}
	if env.Header.EventType != eventMessageReceive {
		return nil, nil
	}
	if env.Header.AppID != s.cfg.appID {
		s.cfg.logf("lark bot: ignore event from another app")
		return nil, nil
	}

	m := env.Event.Message
	sender := env.Event.Sender.SenderID.OpenID
	if env.Event.Sender.SenderType != "user" || sender == "" {
		return nil, nil // only real people; apps and bots never enter the owner or guest path
	}
	if m.MessageID == "" || m.ChatID == "" {
		return nil, nil
	}
	if m.MessageType != "text" && m.MessageType != "post" {
		return nil, nil // images, files, merged forwards and other types are not text triggers yet
	}

	ownerID := s.cfg.identity.OwnerOpenID()
	botID, err := s.botOpenID(ctx)
	if err != nil {
		return nil, err
	}
	chatKind, topicID, topicRoot := routeChat(m.ChatType, m.ThreadID, m.RootID, m.MessageID)

	switch m.ChatType {
	case "p2p":
		if sender != ownerID {
			return nil, nil // another person's private chat: no owner authority, no guest path for the bot DM
		}
	case "group":
		if !mentionsBot(m.Mentions, botID) {
			return nil, nil // a group message counts only when it really mentions this bot
		}
		if !s.cfg.identity.GroupAllowed(m.ChatID) {
			return nil, nil // the host's group policy projection says this chat is not enabled
		}
	default:
		return nil, nil
	}

	text, err := extractText(m.MessageType, m.Content, m.Mentions)
	if err != nil || strings.TrimSpace(text) == "" {
		return nil, nil
	}

	isOwner := m.ChatType == "p2p" || sender == ownerID
	owner := isOwner
	msg := wire.ChannelMessage{
		ID:        m.MessageID,
		Text:      text,
		ChatID:    m.ChatID,
		ChatKind:  chatKind,
		TopicID:   topicID,
		TopicRoot: topicRoot,
		ReplyTo:   m.ParentID,
		Owner:     &owner,
	}
	if !isOwner {
		// Explicit false plus the guest descriptor is what old hosts still reject safely (blueprint 5.4, T7).
		msg.Guest = &wire.ChannelGuestIdentity{
			Version:   2,
			SenderID:  sender,
			ChatID:    m.ChatID,
			Trigger:   "mention",
			RequestID: m.MessageID,
		}
	}

	if err := s.receive(ctx, msg); err != nil {
		return nil, err
	}
	return nil, nil
}

func routeChat(chatType, threadID, rootID, messageID string) (kind, topicID, topicRoot string) {
	if chatType != "group" {
		return "direct", "", ""
	}
	if threadID != "" {
		topicRoot = messageID
		if rootID != "" && rootID != messageID {
			topicRoot = rootID
		}
		return "topic", threadID, topicRoot
	}
	return "group", "", messageID
}

func mentionsBot(mentions []mention, botID string) bool {
	for _, m := range mentions {
		if m.ID.OpenID == botID {
			return true
		}
	}
	return false
}

// extractText reads the text or rich-text content and replaces the platform's @_user_N placeholders with the
// mention names, so the host never sees internal keys.
func extractText(msgType, content string, mentions []mention) (string, error) {
	switch msgType {
	case "text":
		var body struct {
			Text string `json:"text"`
		}
		if err := json.Unmarshal([]byte(content), &body); err != nil {
			return "", err
		}
		return resolvePlaceholders(body.Text, mentions), nil
	case "post":
		return extractPostText(content, mentions)
	default:
		return "", fmt.Errorf("unsupported message type %q", msgType)
	}
}

func resolvePlaceholders(text string, mentions []mention) string {
	for _, m := range mentions {
		if m.Key == "" {
			continue
		}
		replacement := "@" + strings.TrimSpace(m.Name)
		if strings.TrimSpace(m.Name) == "" {
			replacement = ""
		}
		text = strings.ReplaceAll(text, m.Key, replacement)
	}
	return strings.TrimSpace(text)
}

// extractPostText walks a post body: title first, then every paragraph's text, link, and at runs in order.
// It handles both Feishu's flat inbound im.message.receive_v1 post shape ({"title":..., "content":[...]})
// and locale-wrapped post shapes ({"zh_cn": {...}}, {"en_us": {...}}, or any other locale key).
func extractPostText(content string, mentions []mention) (string, error) {
	body, err := unwrapPostBody(content)
	if err != nil {
		return "", err
	}
	if body == nil {
		// Unknown non-post shape: keep every text node deterministically.
		return extractAnyText(content, mentions), nil
	}
	var parts []string
	if title := strings.TrimSpace(body.Title); title != "" {
		parts = append(parts, title)
	}
	for _, para := range body.Content {
		var line strings.Builder
		for _, node := range para {
			switch node.Tag {
			case "text", "md", "code_block":
				line.WriteString(node.Text)
			case "a":
				if node.Text != "" {
					line.WriteString(node.Text)
				} else if node.Href != "" {
					line.WriteString(node.Href)
				}
			case "at":
				name := strings.TrimSpace(node.UserName)
				if name == "" && node.UserID != "" {
					for _, m := range mentions {
						if m.Key == node.UserID || m.ID.OpenID == node.UserID {
							name = strings.TrimSpace(m.Name)
							break
						}
					}
				}
				if name != "" {
					line.WriteString("@" + name)
				} else if strings.HasPrefix(node.UserID, "@_") {
					line.WriteString(node.UserID)
				}
			}
		}
		if t := strings.TrimSpace(line.String()); t != "" {
			parts = append(parts, t)
		}
	}
	return resolvePlaceholders(strings.Join(parts, "\n"), mentions), nil
}

func unwrapPostBody(content string) (*postBody, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal([]byte(content), &top); err != nil {
		return nil, err
	}
	if len(top) == 0 {
		return nil, nil
	}
	if isFlatPost(top) {
		var flat postBody
		if err := json.Unmarshal([]byte(content), &flat); err == nil {
			return &flat, nil
		}
	}
	for _, locale := range []string{"zh_cn", "en_us", "ja_jp", "default"} {
		raw, ok := top[locale]
		if !ok {
			continue
		}
		var b *postBody
		if err := json.Unmarshal(raw, &b); err == nil && b != nil {
			return b, nil
		}
	}
	keys := make([]string, 0, len(top))
	for k := range top {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		var inner map[string]json.RawMessage
		if json.Unmarshal(top[k], &inner) != nil || !isFlatPost(inner) {
			continue
		}
		var b *postBody
		if err := json.Unmarshal(top[k], &b); err == nil && b != nil {
			return b, nil
		}
	}
	return nil, nil
}

func isFlatPost(obj map[string]json.RawMessage) bool {
	if raw, ok := obj["content"]; ok {
		var paras [][]postNode
		if json.Unmarshal(raw, &paras) == nil && paras != nil {
			return true
		}
	}
	if raw, ok := obj["title"]; ok {
		var title string
		if json.Unmarshal(raw, &title) == nil {
			return true
		}
	}
	return false
}

type postBody struct {
	Title   string       `json:"title"`
	Content [][]postNode `json:"content"`
}

type postNode struct {
	Tag      string `json:"tag"`
	Text     string `json:"text"`
	Href     string `json:"href"`
	UserName string `json:"user_name"`
	UserID   string `json:"user_id"`
}

// extractAnyText is the fallback for an unrecognized post payload: collect text fields deterministically.
func extractAnyText(content string, mentions []mention) string {
	var doc any
	if err := json.Unmarshal([]byte(content), &doc); err != nil {
		return ""
	}
	var texts []string
	var walk func(any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			if tag, _ := x["tag"].(string); tag == "text" {
				if t, _ := x["text"].(string); t != "" {
					texts = append(texts, t)
				}
			}
			keys := make([]string, 0, len(x))
			for k := range x {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				walk(x[k])
			}
		case []any:
			for _, vv := range x {
				walk(vv)
			}
		}
	}
	walk(doc)
	return resolvePlaceholders(strings.Join(texts, "\n"), mentions)
}

var errReceiveTimeout = errors.New("channel.receive timed out")

func (s *Service) receive(ctx context.Context, m wire.ChannelMessage) error {
	recvCtx, cancel := context.WithTimeout(ctx, s.cfg.receiveTimeout)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- s.cfg.host.ChannelReceive(recvCtx, s.cfg.contribution, m)
	}()
	select {
	case err := <-done:
		return err
	case <-recvCtx.Done():
		if errors.Is(recvCtx.Err(), context.DeadlineExceeded) {
			return errReceiveTimeout
		}
		return recvCtx.Err()
	}
}
