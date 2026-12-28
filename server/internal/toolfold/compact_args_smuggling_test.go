package toolfold

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode"

	"pgregory.net/rapid"
)

func TestRoutineUsesFollowupCaseInsensitiveAndDuplicateKeys(t *testing.T) {
	// Downstream ToolScheduleFollowup and ToolScheduleRoutine decode JSON into Go structs via
	// encoding/json (case-insensitive field matching). RoutineUsesFollowup must classify and
	// detect workflow conflicts case-insensitively so casing cannot bypass the followupAllowed
	// gate or silently drop conflicting routine/follow-up options.
	for _, tc := range []struct {
		name     string
		raw      string
		followup bool
		wantErr  bool
	}{
		{"uppercase AT routes to followup", `{"AT":"1h","prompt":"Check"}`, true, false},
		{"mixed-case Every routes to followup", `{"Every":"1h","prompt":"Check"}`, true, false},
		{"mixed-case Stall_Policy routes to followup", `{"cron":"*/5 * * * *","Stall_Policy":"keep_waiting"}`, true, false},
		{"unicode EqualFold long-s stall_policy routes to followup", "{\"cron\":\"*/5 * * * *\",\"\u017ftall_policy\":\"keep_waiting\"}", true, false},
		{"mixed-case New_Conversation routes to followup", `{"cron":"*/5 * * * *","New_Conversation":true}`, true, false},
		{"uppercase WAKE_ON routes to followup", `{"WAKE_ON":{"kind":"reply"},"prompt":"Check"}`, true, false},
		{"lowercase at + uppercase ID conflicts", `{"at":"1h","ID":"routine-1"}`, false, true},
		{"uppercase AT + lowercase id conflicts", `{"AT":"1h","id":"routine-1"}`, false, true},
		{"lowercase at + uppercase TIME conflicts", `{"at":"1h","TIME":"09:00"}`, false, true},
		{"lowercase at + mixed Weekdays conflicts", `{"at":"1h","Weekdays":[1,2]}`, false, true},
		{"lowercase at + uppercase ENABLED conflicts", `{"at":"1h","ENABLED":false}`, false, true},
		{"lowercase at + uppercase PAGE_ID conflicts", `{"at":"1h","PAGE_ID":"p1"}`, false, true},
		{"lowercase at + uppercase REPORT conflicts", `{"at":"1h","REPORT":true}`, false, true},
		{"lowercase at + uppercase EXECUTION_MACHINE_ID conflicts", `{"at":"1h","EXECUTION_MACHINE_ID":"remote"}`, false, true},
		{"lowercase at + uppercase RUN_IF null conflicts", `{"at":"1h","RUN_IF":null}`, false, true},
		{"lowercase at + uppercase ACK_ALERT conflicts", `{"at":"1h","ACK_ALERT":"failure:1"}`, false, true},
		{"lowercase at + uppercase ACK_NOTE conflicts", `{"at":"1h","ACK_NOTE":"done"}`, false, true},
		{"duplicate exact key rejected", `{"at":"1h","at":"2h","prompt":"Check"}`, false, true},
		{"duplicate case-folded key rejected", `{"at":"1h","AT":"2h","prompt":"Check"}`, false, true},
		{"duplicate routine key rejected", `{"id":"r1","ID":"r2"}`, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := RoutineUsesFollowup(json.RawMessage(tc.raw))
			if (err != nil) != tc.wantErr || got != tc.followup {
				t.Fatalf("RoutineUsesFollowup(%s) = (%v, %v); want (%v, err=%v)", tc.raw, got, err, tc.followup, tc.wantErr)
			}
		})
	}
}

func TestValidateCompactCallAndDispatchPlanRejectDuplicateKeys(t *testing.T) {
	for _, tc := range []struct {
		name string
		tool string
		raw  string
	}{
		{
			"schedule_followup duplicate at key",
			"schedule_followup",
			`{"at":"","at":"1h","prompt":"Check status"}`,
		},
		{
			"agent_send duplicate session_id key",
			"agent_send",
			`{"machine":"local","session_id":"a","session_id":"b","text":"hi"}`,
		},
		{
			"task_dispatch duplicate todo_id key",
			DispatchTool,
			`{"title":"A","prompt":"P","readonly":false,"user_requested":true,"todo_id":"bad\u0000","todo_id":"todo_ok"}`,
		},
		{
			"task_dispatch duplicate role_pipeline key",
			DispatchTool,
			`{"title":"A","prompt":"P","readonly":false,"user_requested":true,"role_pipeline":{"enabled":true,"stages":[]},"role_pipeline":{"enabled":false}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := ValidateCompactCall(tc.tool, json.RawMessage(tc.raw)); err == nil {
				t.Fatalf("ValidateCompactCall(%q, %s) succeeded; want duplicate key error", tc.tool, tc.raw)
			}
		})
	}

	// Duplicate/case-colliding keys inside role_pipeline or its stage objects must be rejected
	// because DispatchPlan forwards the raw role_pipeline JSON verbatim to task_plan.
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{
			"role_pipeline case-colliding enabled key (ENABLED then enabled)",
			`{"title":"A","prompt":"P","readonly":false,"user_requested":true,"role_pipeline":{"ENABLED":true,"enabled":false,"stages":[]}}`,
		},
		{
			"role_pipeline duplicate enabled key",
			`{"title":"A","prompt":"P","readonly":false,"user_requested":true,"role_pipeline":{"enabled":true,"enabled":false,"stages":[]}}`,
		},
		{
			"role_pipeline stage case-colliding prompt key (PROMPT then prompt)",
			`{"title":"A","prompt":"P","readonly":false,"user_requested":true,"role_pipeline":{"enabled":true,"stages":[{"PROMPT":"","role":"@dev","prompt":"Do work"}]}}`,
		},
		{
			"role_pipeline stage duplicate role key",
			`{"title":"A","prompt":"P","readonly":false,"user_requested":true,"role_pipeline":{"enabled":true,"stages":[{"role":"","role":"@dev","prompt":"Do work"}]}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := DispatchPlan(json.RawMessage(tc.raw)); err == nil {
				t.Fatalf("DispatchPlan(%s) succeeded; want error", tc.raw)
			}
		})
	}

	// AdaptSOTACallWithRoles must refuse case-varied role_pipeline when roles are disabled.
	_, _, err := AdaptSOTACallWithRoles(
		DispatchTool,
		json.RawMessage(`{"title":"A","prompt":"P","readonly":false,"user_requested":true,"ROLE_PIPELINE":{"enabled":true,"stages":[{"role":"@dev","prompt":"Work"}]}}`),
		false,
	)
	if err == nil || !strings.Contains(err.Error(), "collaboration roles are off") {
		t.Fatalf("AdaptSOTACallWithRoles(roles=false, ROLE_PIPELINE) = %v; want collaboration roles off error", err)
	}
}

func TestPropertyRoutineUsesFollowupCasingInvariant(t *testing.T) {
	followupKeys := []string{"at", "every", "stall_policy", "new_conversation", "wake_on"}
	routineKeys := []string{"id", "time", "weekdays", "enabled", "page_id", "report", "execution_machine_id", "run_if", "ack_alert", "ack_note"}

	reCase := func(rt *rapid.T, s, label string) string {
		var b strings.Builder
		for _, r := range s {
			if unicode.IsLetter(r) && rapid.Bool().Draw(rt, label) {
				b.WriteRune(unicode.ToUpper(r))
			} else {
				b.WriteRune(r)
			}
		}
		return b.String()
	}

	rapid.Check(t, func(rt *rapid.T) {
		fKey := reCase(rt, rapid.SampledFrom(followupKeys).Draw(rt, "followupKey"), "fCase")
		mixRoutine := rapid.Bool().Draw(rt, "mixRoutine")

		obj := map[string]any{
			fKey:     "1h",
			"prompt": "Check status",
		}
		if mixRoutine {
			rKey := reCase(rt, rapid.SampledFrom(routineKeys).Draw(rt, "routineKey"), "rCase")
			obj[rKey] = "conflict"
		}
		raw, err := json.Marshal(obj)
		if err != nil {
			rt.Fatal(err)
		}

		got, err := RoutineUsesFollowup(raw)
		if mixRoutine {
			if err == nil || got {
				rt.Fatalf("mixed %s: got (%v, %v), want (false, err)", raw, got, err)
			}
		} else {
			if err != nil || !got {
				rt.Fatalf("followup-only %s: got (%v, %v), want (true, nil)", raw, got, err)
			}
		}
	})
}
