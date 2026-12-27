package history

import (
	"context"
	"sort"
	"strings"
	"time"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/norm"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/schema"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/voice"
)

// Structural admission defaults (purely structural: chat kind, owner participation,
// visible message body length; no keyword lists or chat special-cases).
const (
	DefaultMinAdmissionBytesDM    = 120
	DefaultMinAdmissionBytesGroup = 150

	// DefaultPackTargetBodyTokens is the target body-token ceiling when packing
	// consecutive days of the same chat into a single daily extraction call.
	DefaultPackTargetBodyTokens = 8000
	// DefaultPackMaxSpanDays caps the calendar-day span covered by one packed batch.
	DefaultPackMaxSpanDays = 90
)

// StructuralAdmissionConfig configures the structural pre-filter that prevents
// bot chats, groups without owner speech, and tiny fragments from entering the model.
type StructuralAdmissionConfig struct {
	Disabled      bool
	MinDMBytes    int
	MinGroupBytes int
}

// IsRecordingChat reports whether chat refers to a recording source, which has no
// chats/<id>/meta.json and is always treated as an owner recording channel.
func IsRecordingChat(chat string) bool {
	return strings.HasPrefix(strings.TrimSpace(chat), "recordings/")
}

// NormalizeHistoryChatKind maps a KB chat kind onto the closed history admission/tier
// vocabulary. Only canonical "dm" (per server/internal/kb/selection_messages.go) and
// "recording" (for recordings/ sources) stay non-group; "bot" is rejected; empty or
// unrecognized kinds fail closed to "group" so stranger lines cannot self-attribute.
func NormalizeHistoryChatKind(chat, kind string) string {
	if IsRecordingChat(chat) {
		return "recording"
	}
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "dm":
		return "dm"
	case "bot":
		return "bot"
	case "recording":
		return "recording"
	default:
		return "group"
	}
}

func (c StructuralAdmissionConfig) effectiveMinBytes(kind string) int {
	switch NormalizeHistoryChatKind("", kind) {
	case "dm", "recording":
		if c.MinDMBytes > 0 {
			return c.MinDMBytes
		}
		return DefaultMinAdmissionBytesDM
	default:
		if c.MinGroupBytes > 0 {
			return c.MinGroupBytes
		}
		return DefaultMinAdmissionBytesGroup
	}
}

// isOwnerSpokenLine reports whether a KB line is genuinely spoken by the owner.
// Only the KB self-speaker role (norm.Me after voice.Relabel, excluding ghost/agent
// drafts and never matching display names or literal "me") counts as owner speech.
func isOwnerSpokenLine(m KBMessage, kind string) bool {
	l := voice.Relabel(norm.Parse(m.N, m.Text))
	if strings.TrimSpace(l.Body) == "" {
		return false
	}
	return voice.Role(l, kind) == voice.RoleUser
}

// AdmitDayStructuralPrePack evaluates per-day structural rules that must run
// before multi-day packing: bot chats and zero-owner groups (including empty/unknown
// kinds normalized fail-closed to "group") are excluded individually so non-owner
// group days never pack with other days. Short-fragment byte thresholds are evaluated
// on the packed batch by AdmitBatchStructural.
func AdmitDayStructuralPrePack(kind string, day KBDay, cfg StructuralAdmissionConfig) (admit bool, reason string) {
	if cfg.Disabled {
		return true, ""
	}
	k := NormalizeHistoryChatKind("", kind)
	if k == "bot" {
		return false, "structural:bot_chat"
	}
	if k == "group" {
		for _, m := range day.Messages {
			if isOwnerSpokenLine(m, k) {
				return true, ""
			}
		}
		return false, "structural:group_no_owner_speech"
	}
	return true, ""
}

// AdmitBatchStructural evaluates whether a packed batch of 1..m same-chat days
// should enter model extraction using only structural signals: normalized chat kind,
// owner participation in groups, and aggregate visible body length across the batch.
func AdmitBatchStructural(kind string, days []KBDay, cfg StructuralAdmissionConfig) (admit bool, reason string) {
	if cfg.Disabled {
		return true, ""
	}
	k := NormalizeHistoryChatKind("", kind)
	if k == "bot" {
		return false, "structural:bot_chat"
	}
	bodyBytes := 0
	ownerSpoke := false
	for _, day := range days {
		for _, m := range day.Messages {
			l := voice.Relabel(norm.Parse(m.N, m.Text))
			body := strings.TrimSpace(l.Body)
			if body == "" {
				continue
			}
			bodyBytes += len(body)
			if voice.Role(l, k) == voice.RoleUser {
				ownerSpoke = true
			}
		}
	}
	if k == "group" && !ownerSpoke {
		return false, "structural:group_no_owner_speech"
	}
	if bodyBytes < cfg.effectiveMinBytes(k) {
		return false, "structural:short_fragment"
	}
	return true, ""
}

// AdmitDayStructural evaluates whether a single chat-day meets all structural
// admission checks (equivalent to AdmitBatchStructural on a 1-day batch).
func AdmitDayStructural(kind string, day KBDay, cfg StructuralAdmissionConfig) (admit bool, reason string) {
	return AdmitBatchStructural(kind, []KBDay{day}, cfg)
}

// EstimateDayBodyTokens estimates the body token weight of one day's messages
// using the same estimator as curate.dailyParts.
func EstimateDayBodyTokens(day KBDay) int {
	total := 0
	for _, m := range day.Messages {
		l := norm.Parse(m.N, m.Text)
		total += norm.Tokens(l.Speaker+": "+l.Body) + 4
	}
	return total
}

// PackedDay is one admitted queued day ready for same-chat multi-day packing.
type PackedDay struct {
	Ranked   RankedQueueItem
	Day      KBDay
	Privacy  InputPrivacy
	Tokens   int
	ChatMeta KBMeta
}

// PackedBatch is 1..m consecutive days of a single chat sent through the unified
// extraction pipeline. A single day is simply len(Days) == 1.
type PackedBatch struct {
	Chat     string
	ChatMeta KBMeta
	Days     []PackedDay
}

// PackChatDays greedily packs days belonging to the same chat (sorted ascending by
// calendar day) into batches whose estimated body tokens stay within targetBodyTokens
// and whose calendar span stays within maxSpanDays. A single day larger than
// targetBodyTokens forms its own 1-day batch and falls through to curate.dailyParts.
// Chat order follows first appearance in days (preserving ranker priority).
func PackChatDays(days []PackedDay, targetBodyTokens, maxSpanDays int) []PackedBatch {
	if len(days) == 0 {
		return nil
	}
	if targetBodyTokens <= 0 {
		targetBodyTokens = DefaultPackTargetBodyTokens
	}
	if maxSpanDays <= 0 {
		maxSpanDays = DefaultPackMaxSpanDays
	}
	chatOrder := make([]string, 0)
	byChat := make(map[string][]PackedDay)
	for _, d := range days {
		chat := d.Ranked.Item.Chat
		if _, seen := byChat[chat]; !seen {
			chatOrder = append(chatOrder, chat)
		}
		if d.Tokens <= 0 {
			d.Tokens = EstimateDayBodyTokens(d.Day)
		}
		byChat[chat] = append(byChat[chat], d)
	}
	out := make([]PackedBatch, 0, len(days))
	for _, chat := range chatOrder {
		chatDays := byChat[chat]
		sort.SliceStable(chatDays, func(i, j int) bool {
			if chatDays[i].Ranked.Item.Day != chatDays[j].Ranked.Item.Day {
				return chatDays[i].Ranked.Item.Day < chatDays[j].Ranked.Item.Day
			}
			return chatDays[i].Ranked.Item.Fingerprint < chatDays[j].Ranked.Item.Fingerprint
		})
		var cur PackedBatch
		cur.Chat = chat
		cur.ChatMeta = chatDays[0].ChatMeta
		curTokens := 0
		flush := func() {
			if len(cur.Days) == 0 {
				return
			}
			out = append(out, cur)
			cur = PackedBatch{Chat: chat, ChatMeta: chatDays[0].ChatMeta}
			curTokens = 0
		}
		for _, d := range chatDays {
			if d.Tokens > targetBodyTokens {
				flush()
				out = append(out, PackedBatch{Chat: chat, ChatMeta: d.ChatMeta, Days: []PackedDay{d}})
				continue
			}
			if len(cur.Days) > 0 {
				sameMonth := monthOfDay(cur.Days[0].Ranked.Item.Day) == monthOfDay(d.Ranked.Item.Day)
				spanOK := daySpanDays(cur.Days[0].Ranked.Item.Day, d.Ranked.Item.Day) <= maxSpanDays
				if !sameMonth || !spanOK || curTokens+d.Tokens > targetBodyTokens {
					flush()
				}
			}
			cur.Days = append(cur.Days, d)
			curTokens += d.Tokens
		}
		flush()
	}
	return out
}

func monthOfDay(day string) string {
	d := strings.TrimSpace(day)
	if len(d) >= 7 {
		return d[:7]
	}
	return d
}

func daySpanDays(startDay, endDay string) int {
	a, err1 := time.Parse(DayLayout, strings.TrimSpace(startDay))
	b, err2 := time.Parse(DayLayout, strings.TrimSpace(endDay))
	if err1 != nil || err2 != nil {
		return 0
	}
	diff := int(b.Sub(a) / (24 * time.Hour))
	if diff < 0 {
		return -diff
	}
	return diff
}

// BatchCallFunc invokes one rate-gated model call for a rendered daily contract request.
type BatchCallFunc func(ctx context.Context, req ContractRequest) (rawAnswer string, err error)

// BatchDayInput is one queued day and its privacy-filtered KBDay handed to BatchProcessor.
type BatchDayInput struct {
	Item QueueItem
	Day  KBDay
}

// BatchPartOutput is one raw model answer produced for a batch (or one dailyParts chunk).
type BatchPartOutput struct {
	Part       string
	Prompt     string
	Text       string
	Provenance *schema.Provenance
}

// BatchExtractRequest carries one packed chat batch (1..m days) into the shared daily pipeline.
type BatchExtractRequest struct {
	Chat              string
	ChatMeta          KBMeta
	Days              []BatchDayInput
	Language          string
	NowRFC            string
	Multiple          bool
	Privacy           InputPrivacy
	Call              BatchCallFunc
	MaxLineSplitDepth int
	// RoundHasSuccess reports whether any model call in the current executor round has
	// already succeeded. When false, a minimum-slice InputError (HTTP 400/413/422 or
	// invalid_params) returns the error instead of recording a skip so a global gateway
	// or config error never terminates queued days.
	RoundHasSuccess func() bool
}

// BatchReplayRequest re-projects archived raw answers for 1..m days with zero model calls.
type BatchReplayRequest struct {
	Chat     string
	ChatMeta KBMeta
	Days     []BatchDayInput
	Parts    []BatchPartOutput
	Language string
	NowRFC   string
	Privacy  InputPrivacy
}

// BatchExtractResult is the verified projection produced by BatchProcessor.
type BatchExtractResult struct {
	Parts               []BatchPartOutput
	Entries             []*entry.Entry
	Observations        int
	Facts               int
	NonRealFiltered     int
	ModelCalls          int
	Refused             bool
	UnreadableExhausted bool
	InputRejected       bool
	SkipReason          string
	SkippedRanges       []SkippedLineRange
}

// BatchProcessor is the narrow port implemented by internal/curate (history_bridge.go)
// and injected into internal/history so history stays free of any import cycle with curate.
type BatchProcessor interface {
	ExtractBatch(ctx context.Context, req BatchExtractRequest) (*BatchExtractResult, error)
	ReplayBatch(ctx context.Context, req BatchReplayRequest) (*BatchExtractResult, error)
	ValidateRawAnswer(raw string) error
}
