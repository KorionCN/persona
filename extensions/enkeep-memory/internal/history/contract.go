package history

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/model"
)

// Shared daily extraction contract reuse: the history executor
// does NOT define a second prompt or answer cache. Every fresh
// extraction uses the exact daily extraction contract — the embedded
// internal/prompts/daily.md prompt and daily.schema.json — through the same
// model.Model routing the daily lane uses. Raw answers are packed into the
// existing monthly archive (rawarchive.go); there is no new answer cache.

// HistoryDailyMaxTokens mirrors the daily lane's per-unit answer ceiling used when no
// lane-specific ceiling is configured. It is the fallback for direct callers of the
// adapter; the runtime history lane wiring always passes HistoryLaneConfig.MaxTokens
// (default 16384, contract floor 8192).
const HistoryDailyMaxTokens = 12000

// HistoryLaneDefaultMaxTokens is the lane's own default answer ceiling for the
// dedicated history lane model.
const HistoryLaneDefaultMaxTokens = 16384

// ContractRequest is the rendered daily extraction request handed to a
// ContractCaller. The executor's rate gate wraps the CallContract invocation.
type ContractRequest struct {
	Step      string          `json:"step"`
	System    string          `json:"system"`
	UserJSON  string          `json:"user_json"`
	Schema    json.RawMessage `json:"schema"`
	MaxTokens int             `json:"max_tokens"`
	// Multiple reports that this execution has at least two selected units. The adapter uses it together with
	// the step's cache policy; a single-unit run leaves the cache breakpoint off.
	Multiple bool `json:"-"`
	// Identity fields for logging/report correlation (not sent separately).
	Chat string `json:"-"`
	Day  string `json:"-"`
}

// ContractCaller is the model-call port the executor depends on. The production
// adapter is ModelContractCaller over model.Model; tests inject a fake that
// returns synthetic contract JSON and counts calls.
type ContractCaller interface {
	CallContract(ctx context.Context, req ContractRequest) (rawAnswer string, err error)
}

// ModelContractCaller adapts the extension's routed model.Model to the history executor
// contract port. It uses the same "daily" step, prompt and schema as the live
// daily digest, so history extraction shares the exact daily extraction contract.
type ModelContractCaller struct {
	Model     model.Model
	MaxTokens int
	// LaneModel, when non-empty, is the History Lane's dedicated model id. Every
	// contract request then carries Models: []string{LaneModel}, which overrides
	// the main Route's Sonnet/Haiku chain for THIS caller only; the online
	// Curator's model is untouched. Empty inherits the configured route.
	LaneModel string
	// Effort is the optional reasoning-effort hint ("low"|"medium"|"high") passed
	// on model.Request. A capable hub sends it on each candidate of the lane's
	// model.complete chain; older hubs keep the legacy models request.
	Effort string
	// Tier overrides the call tier; zero defaults to model.Small (the daily
	// digest class per model.Request documentation).
	Tier model.Tier
}

// CallContract implements ContractCaller.
func (c *ModelContractCaller) CallContract(ctx context.Context, req ContractRequest) (string, error) {
	if c == nil || c.Model == nil {
		return "", ErrContractModelMissing
	}
	maxTokens := c.MaxTokens
	if maxTokens <= 0 {
		maxTokens = HistoryLaneDefaultMaxTokens
	}
	tier := c.Tier
	if tier == "" {
		tier = model.Small
	}
	mr := model.Request{
		Step:      req.Step,
		Tier:      tier,
		System:    req.System,
		User:      req.UserJSON,
		MaxTokens: maxTokens,
		Schema:    req.Schema,
		Effort:    c.Effort, CacheSystem: model.BatchCache(req.Step, req.Multiple),
	}
	// A dedicated lane model is an explicit single-candidate chain: the Hub tries
	// exactly that model via model.complete's "models" field and never falls back
	// to the online route chain for the lane call.
	if lane := strings.TrimSpace(c.LaneModel); lane != "" {
		mr.Models = []string{lane}
	}
	resp, err := c.Model.Complete(ctx, mr)
	if err != nil {
		return "", err
	}
	return resp.Text, nil
}

// ErrContractModelMissing is returned when the production caller has no model.
var ErrContractModelMissing = contractError("history: contract model is not configured")

type contractError string

func (e contractError) Error() string { return string(e) }
