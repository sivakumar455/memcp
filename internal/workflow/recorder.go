package workflow

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/google/uuid"
	"github.com/sivakumar455/memcp/internal/memory"
)

// Recorder converts a sequence of tool calls into a Workflow.
type Recorder struct {
	store    *Store
	memStore *memory.Store
}

// NewRecorder creates a workflow recorder.
func NewRecorder(wfStore *Store, memStore *memory.Store) *Recorder {
	return &Recorder{store: wfStore, memStore: memStore}
}

// RecordFromSession extracts tool calls from the given session and converts them into a named workflow.
func (r *Recorder) RecordFromSession(name, sessionID, domain, description, tags string, lastN int) (*Workflow, []Step, error) {
	if lastN <= 0 {
		lastN = 50
	}
	calls, err := r.memStore.GetRecentToolCalls(sessionID, lastN)
	if err != nil {
		return nil, nil, fmt.Errorf("fetching tool calls: %w", err)
	}
	if len(calls) == 0 {
		return nil, nil, fmt.Errorf("no tool calls found in session %q", sessionID)
	}

	// Reverse so oldest-first (chronological order)
	for i, j := 0, len(calls)-1; i < j; i, j = i+1, j-1 {
		calls[i], calls[j] = calls[j], calls[i]
	}

	wf := Workflow{
		ID:          uuid.New().String(),
		Name:        name,
		Domain:      domain,
		Description: description,
		Tags:        tags,
		Version:     1,
		CreatedFrom: "session:" + sessionID,
	}

	// Build trigger pattern from first tool call's args
	if len(calls) > 0 && calls[0].ArgsSummary != "" {
		wf.TriggerPattern = extractTriggerHint(calls[0].ArgsSummary)
	}

	steps := convertCallsToSteps(wf.ID, calls)

	if err := r.store.CreateWorkflow(wf); err != nil {
		return nil, nil, fmt.Errorf("saving workflow: %w", err)
	}
	for _, st := range steps {
		if err := r.store.AddStep(st); err != nil {
			return nil, nil, fmt.Errorf("saving step %d: %w", st.StepOrder, err)
		}
	}

	return &wf, steps, nil
}

// TeachWorkflow creates a workflow from manually provided steps.
func (r *Recorder) TeachWorkflow(name, domain, description, triggerPattern, tags string, rawSteps []StepInput) (*Workflow, []Step, error) {
	wf := Workflow{
		ID:             uuid.New().String(),
		Name:           name,
		Domain:         domain,
		Description:    description,
		TriggerPattern: triggerPattern,
		Tags:           tags,
		Version:        1,
		CreatedFrom:    "manual",
	}

	if err := r.store.CreateWorkflow(wf); err != nil {
		return nil, nil, fmt.Errorf("saving workflow: %w", err)
	}

	var steps []Step
	for i, raw := range rawSteps {
		st := Step{
			ID:             uuid.New().String(),
			WorkflowID:     wf.ID,
			StepOrder:      i + 1,
			Action:         raw.Action,
			ToolCall:       raw.ToolCall,
			ArgsTemplate:   raw.ArgsTemplate,
			ExpectedResult: raw.ExpectedResult,
			OnSuccess:      raw.OnSuccess,
			OnFailure:      raw.OnFailure,
			Notes:          raw.Notes,
		}
		if st.OnSuccess == "" {
			st.OnSuccess = "next"
		}
		if st.OnFailure == "" {
			st.OnFailure = "abort"
		}
		if err := r.store.AddStep(st); err != nil {
			return nil, nil, fmt.Errorf("saving step %d: %w", st.StepOrder, err)
		}
		steps = append(steps, st)
	}

	return &wf, steps, nil
}

// StepInput is the user-facing input for manually teaching a step.
type StepInput struct {
	Action         string `json:"action"`
	ToolCall       string `json:"tool_call,omitempty"`
	ArgsTemplate   string `json:"args_template,omitempty"`
	ExpectedResult string `json:"expected_result,omitempty"`
	OnSuccess      string `json:"on_success,omitempty"`
	OnFailure      string `json:"on_failure,omitempty"`
	Notes          string `json:"notes,omitempty"`
}

// --- Internal helpers ---

func convertCallsToSteps(workflowID string, calls []*memory.ToolCall) []Step {
	var steps []Step
	for i, tc := range calls {
		action := fmt.Sprintf("Call %s", tc.ToolName)
		if tc.ArgsSummary != "" {
			action += ": " + truncateStr(tc.ArgsSummary, 100)
		}

		argsTemplate := parameterize(tc.ArgsSummary)

		expectedResult := ""
		if tc.ResultSummary != "" {
			expectedResult = truncateStr(tc.ResultSummary, 200)
		}

		steps = append(steps, Step{
			ID:             uuid.New().String(),
			WorkflowID:     workflowID,
			StepOrder:      i + 1,
			Action:         action,
			ToolCall:       tc.ToolName,
			ArgsTemplate:   argsTemplate,
			ExpectedResult: expectedResult,
			OnSuccess:      "next",
			OnFailure:      "abort",
		})
	}
	return steps
}

// parameterize detects environment-specific values in args and replaces them
// with {{variable}} placeholders.
func parameterize(args string) string {
	if args == "" {
		return ""
	}

	result := args

	envRe := regexp.MustCompile(`\b(qe\d{1,2}(?:bgenv)?|env\d{1,3}|pet\d|prod\d?)\b`)
	if envRe.MatchString(result) {
		result = envRe.ReplaceAllString(result, "{{env}}")
	}

	nsRe := regexp.MustCompile(`\b[\w-]+-(?:backend|backend-services)\b`)
	if nsRe.MatchString(result) {
		result = nsRe.ReplaceAllString(result, "{{namespace}}")
	}

	// UUID patterns
	uuidRe := regexp.MustCompile(`\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b`)
	if uuidRe.MatchString(result) {
		result = uuidRe.ReplaceAllString(result, "{{id}}")
	}

	// Pod name patterns (xxx-xxx-xxxxx-xxxxx)
	podRe := regexp.MustCompile(`\b[\w]+-[\w]+-[0-9a-z]{5,10}-[0-9a-z]{5}\b`)
	if podRe.MatchString(result) {
		result = podRe.ReplaceAllString(result, "{{pod}}")
	}

	// Trace ID patterns (hex strings 16+ chars)
	traceRe := regexp.MustCompile(`\b[0-9a-f]{16,32}\b`)
	if traceRe.MatchString(result) {
		result = traceRe.ReplaceAllString(result, "{{trace_id}}")
	}

	return result
}

// extractTriggerHint builds a simple trigger pattern from the first tool call's args.
func extractTriggerHint(args string) string {
	// Try to parse as JSON and extract key fields
	var m map[string]interface{}
	if json.Unmarshal([]byte(args), &m) == nil {
		var hints []string
		for _, key := range []string{"operation", "query", "env", "topic"} {
			if v, ok := m[key]; ok {
				hints = append(hints, fmt.Sprintf("%v", v))
			}
		}
		if len(hints) > 0 {
			return strings.Join(hints, ".*")
		}
	}
	return ""
}

func truncateStr(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen-3] + "..."
}
