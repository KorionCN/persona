package toolfold

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"unicode"
)

var errNotObject = errors.New("not a JSON object")

type duplicateKeyError struct {
	key  string
	prev string
}

func (e duplicateKeyError) Error() string {
	return fmt.Sprintf("duplicate argument %q (collides with %q)", e.key, e.prev)
}

// decodeUniqueObject decodes a single JSON object and rejects non-objects, trailing tokens,
// exact duplicate keys, and keys that collide under Go encoding/json's case-insensitive matching.
func decodeUniqueObject(raw json.RawMessage) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return nil, errNotObject
	}
	out := make(map[string]json.RawMessage)
	seenASCII := make(map[string]string)
	var nonASCIIKeys []string
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, errNotObject
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, errNotObject
		}
		lower := strings.ToLower(key)
		if prev, dup := seenASCII[lower]; dup {
			return nil, duplicateKeyError{key: key, prev: prev}
		}
		if hasNonASCII(key) || len(nonASCIIKeys) > 0 {
			for prev := range out {
				if strings.EqualFold(prev, key) {
					return nil, duplicateKeyError{key: key, prev: prev}
				}
			}
		}
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return nil, errNotObject
		}
		seenASCII[lower] = key
		if hasNonASCII(key) {
			nonASCIIKeys = append(nonASCIIKeys, key)
		}
		out[key] = val
	}
	endTok, err := dec.Token()
	if err != nil || endTok != json.Delim('}') {
		return nil, errNotObject
	}
	var tail any
	if err := dec.Decode(&tail); err != io.EOF {
		return nil, errNotObject
	}
	return out, nil
}

func hasNonASCII(s string) bool {
	for i := range len(s) {
		if s[i] >= 0x80 {
			return true
		}
	}
	return false
}

func hasFoldedKey(args map[string]json.RawMessage, target string) bool {
	if _, ok := args[target]; ok {
		return true
	}
	for k := range args {
		if strings.EqualFold(k, target) {
			return true
		}
	}
	return false
}

func foldedValue(args map[string]json.RawMessage, target string) (json.RawMessage, bool) {
	if v, ok := args[target]; ok {
		return v, true
	}
	for k, v := range args {
		if strings.EqualFold(k, target) {
			return v, true
		}
	}
	return nil, false
}

type dispatchInput struct {
	Title         string          `json:"title"`
	Prompt        string          `json:"prompt"`
	TodoID        string          `json:"todo_id,omitempty"`
	Machine       string          `json:"machine,omitempty"`
	Cwd           string          `json:"cwd,omitempty"`
	Tier          string          `json:"tier,omitempty"`
	RolePipeline  json.RawMessage `json:"role_pipeline,omitempty"`
	Readonly      *bool           `json:"readonly"`
	Workspace     *string         `json:"workspace,omitempty"`
	DoneWhen      []string        `json:"done_when,omitempty"`
	Goal          string          `json:"goal,omitempty"`
	UserRequested *bool           `json:"user_requested"`
}

var compactFields = map[string][]string{
	DispatchTool:        {"title", "prompt", "todo_id", "machine", "cwd", "tier", "role_pipeline", "readonly", "workspace", "done_when", "goal", "user_requested"},
	"agent_send":        {"machine", "session_id", "text", "effort", "resume", "resume_why", "attachments"},
	"schedule_followup": {"at", "prompt", "title", "wake_on", "push", "delivery", "user_requested"},
}

// ValidateCompactCall rejects parameters offered only through the advanced tool. Servers that advertised the
// legacy schema keep accepting the legacy call shape through the same handler.
func ValidateCompactCall(name string, raw json.RawMessage) error {
	fields, compact := compactFields[name]
	if !compact {
		return nil
	}
	args, err := decodeUniqueObject(raw)
	if err != nil {
		var dup duplicateKeyError
		if errors.As(err, &dup) {
			return fmt.Errorf("%s: %w", name, err)
		}
		return fmt.Errorf("%s requires an argument object", name)
	}
	advanced := map[string]string{DispatchTool: "task_plan", "agent_send": AdvancedSendTool, "schedule_followup": "schedule_routine"}[name]
	for _, key := range slices.Sorted(maps.Keys(args)) {
		if !slices.Contains(fields, key) {
			return fmt.Errorf("%s does not accept %q. Discover %s for advanced options", name, key, advanced)
		}
	}
	if todoID, present := args["todo_id"]; name == DispatchTool && present {
		var id string
		if json.Unmarshal(todoID, &id) != nil || strings.TrimSpace(id) == "" || strings.ContainsFunc(id, unicode.IsControl) {
			return errors.New("task_dispatch: todo_id must be a nonempty to-do ID")
		}
	}
	if name == "schedule_followup" {
		var at, prompt string
		if json.Unmarshal(args["at"], &at) != nil || json.Unmarshal(args["prompt"], &prompt) != nil ||
			strings.TrimSpace(at) == "" || strings.TrimSpace(prompt) == "" {
			return errors.New("schedule_followup requires at and prompt")
		}
	}
	return nil
}

// DispatchPlan translates a compact request to one worker task and leaves authorization and execution to task_plan.
func DispatchPlan(raw json.RawMessage) (json.RawMessage, error) {
	if err := ValidateCompactCall(DispatchTool, raw); err != nil {
		return nil, err
	}
	var in dispatchInput
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.Title) == "" || strings.TrimSpace(in.Prompt) == "" || in.Readonly == nil || in.UserRequested == nil {
		return nil, errors.New("task_dispatch requires title, prompt, readonly and user_requested")
	}
	if len(in.DoneWhen) > 6 {
		return nil, errors.New("task_dispatch accepts at most six done_when criteria")
	}
	if len(strings.TrimSpace(string(in.RolePipeline))) > 0 {
		if err := validateDispatchRolePipeline(in.RolePipeline); err != nil {
			return nil, err
		}
	}
	in.TodoID = strings.TrimSpace(in.TodoID)
	var workspace any
	if in.Workspace != nil {
		switch *in.Workspace {
		case "existing":
			if strings.TrimSpace(in.Cwd) == "" {
				return nil, errors.New(`task_dispatch: workspace "existing" requires cwd`)
			}
			workspace = map[string]string{"existing": in.Cwd}
		case "new":
			if strings.TrimSpace(in.Cwd) == "" {
				return nil, errors.New(`task_dispatch: workspace "new" requires a repository cwd`)
			}
			workspace = *in.Workspace
		case "none":
			workspace = *in.Workspace
		default:
			return nil, errors.New(`task_dispatch: workspace must be "new", "existing", or "none"`)
		}
	}
	if strings.TrimSpace(in.Cwd) == "" {
		// task_plan requires a usable cwd or a managed scratch directory. Without a project path there is no Git
		// checkout to set up, and the worker still needs a directory to start in.
		in.Cwd, workspace = "", "scratch"
	}
	type planTask struct {
		dispatchInput
		Workspace any    `json:"workspace,omitempty"`
		Role      string `json:"role"`
	}
	return json.Marshal(struct {
		Tasks []planTask `json:"tasks"`
	}{Tasks: []planTask{{dispatchInput: in, Workspace: workspace, Role: "worker"}}})
}

func validateDispatchRolePipeline(raw json.RawMessage) error {
	obj, err := decodeUniqueObject(raw)
	if err != nil {
		var dup duplicateKeyError
		if errors.As(err, &dup) {
			return fmt.Errorf("task_dispatch: invalid role_pipeline: %w", err)
		}
		return errors.New("task_dispatch: role_pipeline must be a JSON object")
	}
	if rawStages, ok := foldedValue(obj, "stages"); ok {
		var stages []json.RawMessage
		if json.Unmarshal(rawStages, &stages) == nil {
			for i, stRaw := range stages {
				if _, err := decodeUniqueObject(stRaw); err != nil {
					var dup duplicateKeyError
					if errors.As(err, &dup) {
						return fmt.Errorf("task_dispatch: invalid role_pipeline stage %d: %w", i+1, err)
					}
				}
			}
		}
	}
	var spec struct {
		Enabled bool `json:"enabled"`
		Stages  []struct {
			Role          string   `json:"role"`
			Prompt        string   `json:"prompt"`
			ParallelRoles []string `json:"parallel_roles"`
		} `json:"stages"`
	}
	if err := json.Unmarshal(raw, &spec); err != nil {
		return fmt.Errorf("task_dispatch: invalid role_pipeline: %w", err)
	}
	if !spec.Enabled {
		return nil
	}
	if len(spec.Stages) == 0 {
		return errors.New("task_dispatch: role_pipeline with enabled=true requires explicit stages with each stage's role and prompt")
	}
	for i, st := range spec.Stages {
		if strings.TrimSpace(st.Prompt) == "" {
			return fmt.Errorf("task_dispatch: role_pipeline stage %d requires a non-empty prompt authored for that stage", i+1)
		}
		hasParallel := slices.ContainsFunc(st.ParallelRoles, func(r string) bool { return strings.TrimSpace(r) != "" })
		if strings.TrimSpace(st.Role) == "" && !hasParallel {
			return fmt.Errorf("task_dispatch: role_pipeline stage %d requires a role or parallel_roles", i+1)
		}
	}
	return nil
}

// AdaptSOTACall translates a validated alias to its existing operation. Legacy calls pass through untouched.
func AdaptSOTACall(name string, raw json.RawMessage) (string, json.RawMessage, error) {
	return AdaptSOTACallWithRoles(name, raw, true)
}

// AdaptSOTACallWithRoles translates a validated alias while enforcing whether collaboration roles are enabled.
func AdaptSOTACallWithRoles(name string, raw json.RawMessage, rolesEnabled bool) (string, json.RawMessage, error) {
	if name == DispatchTool {
		if !rolesEnabled && len(raw) > 0 {
			if args, err := decodeUniqueObject(raw); err == nil && hasFoldedKey(args, "role_pipeline") {
				return SOTAAuthority(name), nil, errors.New(`task_dispatch does not accept "role_pipeline" when collaboration roles are off`)
			}
		}
		plan, err := DispatchPlan(raw)
		return SOTAAuthority(name), plan, err
	}
	return SOTAAuthority(name), raw, nil
}

// RoutineUsesFollowup selects the advanced follow-up handler for options specific to that existing workflow.
// Mixing the two sets is refused instead of silently dropping one workflow's options.
func RoutineUsesFollowup(raw json.RawMessage) (bool, error) {
	args, err := decodeUniqueObject(raw)
	if err != nil {
		var dup duplicateKeyError
		if errors.As(err, &dup) {
			return false, fmt.Errorf("schedule_routine: %w", err)
		}
		return false, errors.New("schedule_routine requires an argument object")
	}
	followup := []string{"at", "every", "stall_policy", "new_conversation", "wake_on"}
	if !slices.ContainsFunc(followup, func(key string) bool { return hasFoldedKey(args, key) }) {
		return false, nil
	}
	for _, key := range []string{"id", "time", "weekdays", "enabled", "page_id", "report", "execution_machine_id", "run_if", "ack_alert", "ack_note"} {
		if hasFoldedKey(args, key) {
			return false, fmt.Errorf("schedule_routine: %s cannot be combined with advanced follow-up options", key)
		}
	}
	return true, nil
}
