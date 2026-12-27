package model

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/nwverse/persona/sdk/go/wire"
)

func TestRefused(t *testing.T) {
	for msg, want := range map[string]bool{
		"model.complete: ai: the model declined to answer":           true,
		"model.complete: upstream stop_reason refusal":               true,
		"model.complete: finish_reason content_filter":               true,
		"model.complete: dial tcp 127.0.0.1:443: connection refused": false,
		"model.complete: 529 overloaded":                             false,
		`model.complete: ai: HTTP 400: {"error":{"message":"the request was rejected as invalid","type":"invalid_request_error"}}`: true,
	} {
		if got := refused(msg); got != want {
			t.Errorf("refused(%q) = %v, want %v", msg, got, want)
		}
	}
}

func TestFromInvalidOutput(t *testing.T) {
	r, ok := fromInvalidOutput([]byte(`{"problem":"$.observations[0]: missing \"facet\"","text":"{\"observations\":[{}]}","usage":{"input_tokens":10,"output_tokens":5}}`))
	if !ok || r.Text != `{"observations":[{}]}` || r.InTokens != 10 || r.OutTokens != 5 || r.Nonconforming == "" {
		t.Fatalf("reply: %+v %v", r, ok)
	}
	if _, ok := fromInvalidOutput([]byte(`{"problem":"empty","text":""}`)); ok {
		t.Fatal("an empty reply is not taken")
	}
	if _, ok := fromInvalidOutput(nil); ok {
		t.Fatal("no data is not a reply")
	}
}

func TestClassifyUpstreamErrorByHTTPStatusAndData(t *testing.T) {
	// Structured http_status in Data (forward-compatible with #43766) takes precedence.
	err429Data := ClassifyUpstreamError(wire.ModelErrorCodeModelFailed, "quota", json.RawMessage(`{"http_status":429}`), []string{"m1"})
	if !errors.Is(err429Data, ErrRateLimited) || !errors.Is(err429Data, ErrUnavailable) {
		t.Fatalf("structured 429 = %v, want ErrRateLimited+ErrUnavailable", err429Data)
	}
	err413Data := ClassifyUpstreamError(wire.ModelErrorCodeModelFailed, "oversized", json.RawMessage(`{"http_status":413}`), []string{"m1"})
	if cause, ok := SplitCauseOf(err413Data); !ok || cause != SplitCauseInput || !errors.Is(err413Data, ErrInputRejected) {
		t.Fatalf("structured 413 = (%v, cause=%q, ok=%v), want SplitCauseInput", err413Data, cause, ok)
	}

	// Fallback to "HTTP <code>" tag from hub Message (no English prose matching).
	err429Msg := ClassifyUpstreamError(wire.ModelErrorCodeModelFailed, "model.complete: ai: HTTP 429: too fast", nil, []string{"m1"})
	if !errors.Is(err429Msg, ErrRateLimited) {
		t.Fatalf("HTTP 429 message = %v, want ErrRateLimited", err429Msg)
	}
	err400Msg := ClassifyUpstreamError(wire.ModelErrorCodeModelFailed, "model.complete: ai: HTTP 400: bad payload", nil, []string{"m1"})
	if !errors.Is(err400Msg, ErrInputRejected) {
		t.Fatalf("HTTP 400 message = %v, want ErrInputRejected", err400Msg)
	}
	errInvalidParams := ClassifyUpstreamError(wire.ModelErrorCodeInvalidParams, "invalid request shape", nil, []string{"m1"})
	if !errors.Is(errInvalidParams, ErrInputRejected) {
		t.Fatalf("invalid_params = %v, want ErrInputRejected", errInvalidParams)
	}

	// 5xx and model_not_found must stay unclassified (transient / model unavailable).
	if got := ClassifyUpstreamError(wire.ModelErrorCodeModelFailed, "model.complete: ai: HTTP 503: backend down", nil, []string{"m1"}); got != nil {
		t.Fatalf("HTTP 503 must return nil, got %v", got)
	}
	if got := ClassifyUpstreamError(wire.ModelErrorCodeModelFailed, "model.complete: ai: HTTP 400: model_not_found", nil, []string{"m1"}); got != nil {
		t.Fatalf("model_not_found 400 must return nil, got %v", got)
	}
}
