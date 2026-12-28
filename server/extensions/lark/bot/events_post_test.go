package bot

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

func TestFlatPostMessagePreservesTitleMentionsAndInlineParagraphs(t *testing.T) {
	// Feishu im.message.receive_v1 delivers rich-text post messages in flat shape
	// {"title": "...", "content": [[...]]} without a zh_cn/en_us locale wrapper.
	flatContent, err := json.Marshal(map[string]any{
		"title": "Release check",
		"content": [][]map[string]any{
			{
				{"tag": "at", "user_id": "ou_bot_1", "user_name": "Bot"},
				{"tag": "text", "text": " please review "},
				{"tag": "a", "text": "PR 42", "href": "https://example.com/pr/42"},
				{"tag": "text", "text": " today"},
			},
			{
				{"tag": "text", "text": "Second paragraph"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	env, err := json.Marshal(map[string]any{
		"schema": "2.0",
		"header": map[string]any{
			"event_id":   "e_flat_post",
			"event_type": "im.message.receive_v1",
			"app_id":     testAppID,
		},
		"event": map[string]any{
			"sender": map[string]any{
				"sender_id":   map[string]any{"open_id": "ou_guest_9"},
				"sender_type": "user",
			},
			"message": map[string]any{
				"message_id":   "om_flat_post",
				"chat_id":      "oc_group_1",
				"chat_type":    "group",
				"message_type": "post",
				"content":      string(flatContent),
				"mentions": []map[string]any{
					{"key": "@_user_1", "name": "Bot", "id": map[string]any{"open_id": testBotOpenID}},
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	h := &fakeHost{}
	s := newTestService(h, &fakeIdentity{owner: testOwnerOpenID, groups: map[string]bool{"oc_group_1": true}})
	if _, err := s.handlePayload(context.Background(), env); err != nil {
		t.Fatal(err)
	}
	if len(h.calls) != 1 {
		t.Fatalf("calls = %d, want 1", len(h.calls))
	}
	want := "Release check\n@Bot please review PR 42 today\nSecond paragraph"
	if got := h.calls[0].Message.Text; got != want {
		t.Fatalf("flat post text = %q, want %q", got, want)
	}
}

func TestFlatTitleOnlyPostIsNotDropped(t *testing.T) {
	flatContent, err := json.Marshal(map[string]any{
		"title":   "Can you check the alert screenshot?",
		"content": [][]map[string]any{{{"tag": "img", "image_key": "img_1"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	env, err := json.Marshal(map[string]any{
		"schema": "2.0",
		"header": map[string]any{
			"event_id":   "e_title_post",
			"event_type": "im.message.receive_v1",
			"app_id":     testAppID,
		},
		"event": map[string]any{
			"sender": map[string]any{
				"sender_id":   map[string]any{"open_id": testOwnerOpenID},
				"sender_type": "user",
			},
			"message": map[string]any{
				"message_id":   "om_title_post",
				"chat_id":      "oc_dm",
				"chat_type":    "p2p",
				"message_type": "post",
				"content":      string(flatContent),
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	h := &fakeHost{}
	s := newTestService(h, &fakeIdentity{owner: testOwnerOpenID})
	if _, err := s.handlePayload(context.Background(), env); err != nil {
		t.Fatal(err)
	}
	if len(h.calls) != 1 {
		t.Fatalf("title-only flat post was dropped: calls = %d, want 1", len(h.calls))
	}
	if got := h.calls[0].Message.Text; got != "Can you check the alert screenshot?" {
		t.Fatalf("text = %q, want title", got)
	}
}

func TestUnknownLocalePostIsDeterministicAndKeepsStructure(t *testing.T) {
	// Multiple unknown locales must resolve deterministically (sorted key order) with title and @mentions intact.
	raw, err := json.Marshal(map[string]any{
		"fr_fr": map[string]any{
			"title": "Titre FR",
			"content": [][]map[string]any{
				{{"tag": "at", "user_id": "ou_bot_1", "user_name": "Bot"}, {"tag": "text", "text": " bonjour"}},
			},
		},
		"de_de": map[string]any{
			"title": "Titel DE",
			"content": [][]map[string]any{
				{{"tag": "at", "user_id": "ou_bot_1", "user_name": "Bot"}, {"tag": "text", "text": " hallo"}},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := "Titel DE\n@Bot hallo"
	for i := range 20 {
		got, err := extractPostText(string(raw), nil)
		if err != nil {
			t.Fatalf("iter %d: %v", i, err)
		}
		if got != want {
			t.Fatalf("iter %d: got %q, want %q", i, got, want)
		}
	}
}

func TestExtractPostTextFlatAndLocaleParityRapid(t *testing.T) {
	locales := []string{"zh_cn", "en_us", "ja_jp", "default", "ko_kr", "de_de"}
	rapid.Check(t, func(rt *rapid.T) {
		title := rapid.StringMatching(`[A-Za-z0-9 ]{0,20}`).Draw(rt, "title")
		paraCount := rapid.IntRange(1, 3).Draw(rt, "paraCount")
		paras := make([][]map[string]any, paraCount)
		var wantParts []string
		if trimmed := strings.TrimSpace(title); trimmed != "" {
			wantParts = append(wantParts, trimmed)
		}
		for i := range paraCount {
			nodeCount := rapid.IntRange(1, 4).Draw(rt, "nodeCount")
			var line strings.Builder
			for range nodeCount {
				kind := rapid.IntRange(0, 2).Draw(rt, "kind")
				switch kind {
				case 0:
					txt := rapid.StringMatching(`[A-Za-z0-9 ]{1,12}`).Draw(rt, "text")
					paras[i] = append(paras[i], map[string]any{"tag": "text", "text": txt})
					line.WriteString(txt)
				case 1:
					name := rapid.StringMatching(`[A-Za-z][A-Za-z0-9]{0,8}`).Draw(rt, "userName")
					paras[i] = append(paras[i], map[string]any{"tag": "at", "user_id": "ou_1", "user_name": name})
					line.WriteString("@" + name)
				case 2:
					linkText := rapid.StringMatching(`[A-Za-z0-9]{1,10}`).Draw(rt, "linkText")
					paras[i] = append(paras[i], map[string]any{"tag": "a", "text": linkText, "href": "https://example.com/" + linkText})
					line.WriteString(linkText)
				}
			}
			if trimmed := strings.TrimSpace(line.String()); trimmed != "" {
				wantParts = append(wantParts, trimmed)
			}
		}
		want := strings.Join(wantParts, "\n")

		flatObj := map[string]any{"title": title, "content": paras}
		flatJSON, err := json.Marshal(flatObj)
		if err != nil {
			rt.Fatal(err)
		}
		gotFlat, err := extractPostText(string(flatJSON), nil)
		if err != nil {
			rt.Fatalf("flat extractPostText error: %v", err)
		}
		if gotFlat != want {
			rt.Fatalf("flat extractPostText = %q, want %q (json=%s)", gotFlat, want, flatJSON)
		}

		loc := rapid.SampledFrom(locales).Draw(rt, "locale")
		wrappedJSON, err := json.Marshal(map[string]any{loc: flatObj})
		if err != nil {
			rt.Fatal(err)
		}
		gotWrapped, err := extractPostText(string(wrappedJSON), nil)
		if err != nil {
			rt.Fatalf("wrapped(%s) extractPostText error: %v", loc, err)
		}
		if gotWrapped != gotFlat {
			rt.Fatalf("wrapped(%s) = %q != flat %q", loc, gotWrapped, gotFlat)
		}
	})
}
