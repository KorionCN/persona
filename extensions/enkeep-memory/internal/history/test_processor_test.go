package history

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/model"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/norm"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/schema"
)

// testBatchProcessor is a test-only BatchProcessor double for unit tests inside
// internal/history (where internal/curate cannot be imported). Full daily pipeline
// integration tests live in internal/curate and package main using curate.HistoryBridge.
type testBatchProcessor struct{}

func newTestBatchProcessor() BatchProcessor { return testBatchProcessor{} }

type testContractWire struct {
	Facts []struct {
		Kind     string `json:"kind"`
		Claim    string `json:"claim"`
		About    string `json:"about"`
		When     string `json:"when"`
		Impact   string `json:"impact"`
		Evidence []struct {
			N       int    `json:"n"`
			Quote   string `json:"quote"`
			Speaker string `json:"speaker"`
		} `json:"evidence"`
	} `json:"facts"`
	Observations []struct {
		Facet    string           `json:"facet"`
		Type     string           `json:"type"`
		Text     string           `json:"text"`
		Domain   string           `json:"domain"`
		Kind     string           `json:"kind"`
		Subject  string           `json:"subject"`
		Target   string           `json:"target"`
		Ctx      string           `json:"ctx"`
		Vt       *entry.ValidTime `json:"vt"`
		Evidence []struct {
			N       int    `json:"n"`
			Quote   string `json:"quote"`
			Speaker string `json:"speaker"`
		} `json:"evidence"`
	} `json:"observations"`
}

func testExtractJSON(raw string) string {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "```") {
		if nl := strings.IndexByte(s, '\n'); nl >= 0 {
			s = strings.TrimSpace(s[nl+1:])
		}
		if strings.HasSuffix(s, "```") {
			s = strings.TrimSpace(s[:len(s)-3])
		}
	}
	start := strings.IndexByte(s, '{')
	end := strings.LastIndexByte(s, '}')
	if start >= 0 && end > start {
		return s[start : end+1]
	}
	return s
}

func (testBatchProcessor) ValidateRawAnswer(raw string) error {
	var w testContractWire
	dec := json.NewDecoder(strings.NewReader(testExtractJSON(raw)))
	if err := dec.Decode(&w); err != nil {
		return err
	}
	if strings.TrimSpace(testExtractJSON(raw)) == "" || !strings.HasPrefix(strings.TrimSpace(testExtractJSON(raw)), "{") {
		return errors.New("history test: not a json object")
	}
	return nil
}

func (p testBatchProcessor) ExtractBatch(ctx context.Context, req BatchExtractRequest) (*BatchExtractResult, error) {
	if req.Call == nil {
		return nil, errors.New("history test: nil Call func")
	}
	type wireLine struct {
		N       int    `json:"n"`
		Time    string `json:"time"`
		Speaker string `json:"speaker"`
		Text    string `json:"text"`
	}
	chatPrivate, namePrivate := req.Privacy.privateChatIdentity(req.Chat)
	chatField := req.Chat
	chatName := req.Chat
	if chatPrivate {
		chatField = ""
	}
	if namePrivate {
		chatName = ""
	}
	var lines []wireLine
	compN := 0
	for _, d := range req.Days {
		for _, m := range d.Day.Messages {
			compN++
			l := norm.Parse(m.N, m.Text)
			lines = append(lines, wireLine{N: compN, Time: l.Time, Speaker: l.Speaker, Text: l.Body})
		}
	}
	payload := map[string]any{
		"day":       req.Days[0].Item.Day,
		"chat":      chatField,
		"chat_name": chatName,
		"language":  req.Language,
		"lines":     lines,
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	creq := ContractRequest{
		Step:      "daily",
		System:    "test-daily-system",
		UserJSON:  string(b),
		Schema:    []byte(`{"type":"object"}`),
		MaxTokens: 4096,
		Multiple:  req.Multiple,
		Chat:      req.Chat,
		Day:       req.Days[0].Item.Day,
	}
	raw, err := req.Call(ctx, creq)
	if err != nil {
		return nil, err
	}
	if verr := p.ValidateRawAnswer(raw); verr != nil {
		return nil, &model.UnreadableOutputError{Message: verr.Error()}
	}
	res, perr := p.project(req.Chat, req.Days, []BatchPartOutput{{Prompt: schema.DailyPrompt, Text: raw}}, req.NowRFC)
	if perr != nil {
		return nil, &model.UnreadableOutputError{Message: perr.Error()}
	}
	res.ModelCalls = 1
	return res, nil
}

func (p testBatchProcessor) ReplayBatch(_ context.Context, req BatchReplayRequest) (*BatchExtractResult, error) {
	return p.project(req.Chat, req.Days, req.Parts, req.NowRFC)
}

func (testBatchProcessor) project(chat string, days []BatchDayInput, parts []BatchPartOutput, nowRFC string) (*BatchExtractResult, error) {
	type coord struct {
		day   string
		origN int
	}
	byComp := map[int]coord{}
	compN := 0
	defaultDay := ""
	ref := chat
	if !strings.HasPrefix(ref, "chats/") {
		ref = "chats/" + ref
	}
	for _, d := range days {
		if defaultDay == "" {
			defaultDay = d.Item.Day
		}
		for _, m := range d.Day.Messages {
			compN++
			byComp[compN] = coord{day: d.Item.Day, origN: m.N}
		}
	}
	res := &BatchExtractResult{Parts: parts}
	for _, pt := range parts {
		var w testContractWire
		if err := json.Unmarshal([]byte(testExtractJSON(pt.Text)), &w); err != nil {
			return nil, err
		}
		originVer := schema.Ruleset + "+history-h3"
		if pv := strings.TrimSpace(pt.Prompt); pv != "" {
			originVer = pv + "@" + schema.Ruleset + "+history-h3"
		}
		for _, f := range w.Facts {
			var evs []entry.Evidence
			minDay, maxDay := "", ""
			for _, e := range f.Evidence {
				c := coord{day: defaultDay, origN: e.N}
				if mapped, ok := byComp[e.N]; ok {
					c = mapped
				}
				if c.day != "" {
					if minDay == "" || c.day < minDay {
						minDay = c.day
					}
					if maxDay == "" || c.day > maxDay {
						maxDay = c.day
					}
				}
				evs = append(evs, entry.Evidence{
					Source: entry.SrcChat, Ref: ref, Day: c.day, N: c.origN,
					Quote: e.Quote, Who: entry.WhoSelf, Role: "user", Era: entry.EraHistory,
				})
			}
			if len(evs) == 0 {
				evs = []entry.Evidence{{Source: entry.SrcChat, Ref: ref, Day: defaultDay, N: 1, Who: entry.WhoSelf, Role: "user", Era: entry.EraHistory}}
				minDay, maxDay = defaultDay, defaultDay
			}
			h := sha256.Sum256([]byte("world|" + norm.Q(f.Claim)))
			ent := &entry.Entry{
				ID: "w-" + hex.EncodeToString(h[:5]), Facet: entry.World, Grain: entry.Action,
				Kind: entry.KindState, Text: f.Claim, Status: entry.Candidate, Origin: entry.Behavior,
				OriginVersion: originVer,
				First:         minDay, Last: maxDay, Updated: nowRFC, Evidence: evs,
			}
			res.Entries = append(res.Entries, ent)
			res.Facts++
		}
		res.Observations += len(w.Observations)
		for _, o := range w.Observations {
			if o.Ctx != "" && o.Ctx != "real" {
				res.NonRealFiltered++
				continue
			}
			var evs []entry.Evidence
			minDay, maxDay := "", ""
			for _, e := range o.Evidence {
				c := coord{day: defaultDay, origN: e.N}
				if mapped, ok := byComp[e.N]; ok {
					c = mapped
				}
				if c.day != "" {
					if minDay == "" || c.day < minDay {
						minDay = c.day
					}
					if maxDay == "" || c.day > maxDay {
						maxDay = c.day
					}
				}
				evs = append(evs, entry.Evidence{
					Source: entry.SrcChat, Ref: ref, Day: c.day, N: c.origN,
					Quote: e.Quote, Who: entry.WhoSelf, Role: "user", Era: entry.EraHistory,
				})
			}
			if len(evs) == 0 {
				evs = []entry.Evidence{{Source: entry.SrcChat, Ref: ref, Day: defaultDay, N: 1, Who: entry.WhoSelf, Role: "user", Era: entry.EraHistory}}
				minDay, maxDay = defaultDay, defaultDay
			}
			facet := entry.Facet(o.Facet)
			if facet == "" {
				facet = entry.World
			}
			h := sha256.Sum256([]byte(string(facet) + "|" + norm.Q(o.Text)))
			ent := &entry.Entry{
				ID: "h-" + hex.EncodeToString(h[:5]), Facet: facet, Grain: entry.Action,
				Type: o.Type, Kind: entry.EntryKind(o.Kind), Domain: o.Domain,
				Subject: o.Subject, Target: o.Target, Text: o.Text, Vt: o.Vt,
				Status: entry.Candidate, Origin: entry.Behavior, OriginVersion: originVer,
				First: minDay, Last: maxDay, Updated: nowRFC, Evidence: evs,
			}
			res.Entries = append(res.Entries, ent)
		}
	}
	return res, nil
}
