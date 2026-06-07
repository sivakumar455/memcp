package workflow

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
)

// ReplayParams are the parameters supplied when replaying a workflow.
type ReplayParams struct {
	Env       string            `json:"env,omitempty"`
	Namespace string            `json:"namespace,omitempty"`
	Variables map[string]string `json:"variables,omitempty"`
	DryRun    bool              `json:"dry_run,omitempty"`
}

// ReplayResult is the full outcome of a workflow replay.
type ReplayResult struct {
	ExecutionID    string       `json:"execution_id"`
	WorkflowName   string       `json:"workflow_name"`
	Outcome        string       `json:"outcome"` // "success", "failure", "aborted", "dry_run"
	StepsCompleted int          `json:"steps_completed"`
	TotalSteps     int          `json:"total_steps"`
	StepResults    []StepResult `json:"step_results"`
	Notes          string       `json:"notes"`
}

// StepExecutor is the callback invoked for each step during replay.
// It receives the step with variables substituted in ArgsTemplate.
// It returns the result text and any error.
type StepExecutor func(step Step) (result string, err error)

// ReplayEngine executes workflows step by step.
type ReplayEngine struct {
	store *Store
}

// NewReplayEngine creates a replay engine.
func NewReplayEngine(store *Store) *ReplayEngine {
	return &ReplayEngine{store: store}
}

// Replay executes a workflow using the provided executor callback and params.
func (re *ReplayEngine) Replay(wf Workflow, steps []Step, params ReplayParams, executor StepExecutor) (*ReplayResult, error) {
	executionID := uuid.New().String()

	// Create execution record
	ctxJSON, _ := json.Marshal(params)
	ex := Execution{
		ID:         executionID,
		WorkflowID: wf.ID,
		TotalSteps: len(steps),
		ContextEnv: string(ctxJSON),
	}
	re.store.CreateExecution(ex)

	result := &ReplayResult{
		ExecutionID:  executionID,
		WorkflowName: wf.Name,
		TotalSteps:   len(steps),
	}

	if params.DryRun {
		return re.dryRun(wf, steps, params, result)
	}

	currentStep := 0
	var stepResults []StepResult

	for currentStep < len(steps) {
		step := steps[currentStep]
		step.ArgsTemplate = substituteVars(step.ArgsTemplate, params)

		slog.Info("Replay executing step", "workflow", wf.Name, "step", step.StepOrder, "action", step.Action)
		start := time.Now()

		stepResult, err := executor(step)
		elapsed := time.Since(start).Milliseconds()

		sr := StepResult{
			StepOrder: step.StepOrder,
			ElapsedMs: elapsed,
		}

		if err != nil {
			sr.Status = "failure"
			sr.Result = err.Error()
			stepResults = append(stepResults, sr)

			nextStep := resolveFailureBranch(step.OnFailure, currentStep, len(steps))
			if nextStep < 0 {
				// Abort
				result.Outcome = "failure"
				result.StepsCompleted = currentStep + 1
				result.StepResults = stepResults
				result.Notes = fmt.Sprintf("Failed at step %d: %s", step.StepOrder, err.Error())
				re.finalizeExecution(executionID, result)
				re.store.IncrementFailure(wf.ID)
				return result, nil
			}
			currentStep = nextStep
			continue
		}

		// Check expected result if defined
		if step.ExpectedResult != "" && !matchesExpected(stepResult, step.ExpectedResult) {
			sr.Status = "failure"
			sr.Result = fmt.Sprintf("unexpected result: %s", truncateStr(stepResult, 200))
			stepResults = append(stepResults, sr)

			nextStep := resolveFailureBranch(step.OnFailure, currentStep, len(steps))
			if nextStep < 0 {
				result.Outcome = "failure"
				result.StepsCompleted = currentStep + 1
				result.StepResults = stepResults
				result.Notes = fmt.Sprintf("Step %d result didn't match expected pattern", step.StepOrder)
				re.finalizeExecution(executionID, result)
				re.store.IncrementFailure(wf.ID)
				return result, nil
			}
			currentStep = nextStep
			continue
		}

		sr.Status = "success"
		sr.Result = truncateStr(stepResult, 500)
		stepResults = append(stepResults, sr)

		nextStep := resolveSuccessBranch(step.OnSuccess, currentStep, len(steps))
		if nextStep < 0 {
			// "done" — early termination
			break
		}
		currentStep = nextStep
	}

	result.Outcome = "success"
	result.StepsCompleted = len(stepResults)
	result.StepResults = stepResults
	re.finalizeExecution(executionID, result)
	re.store.IncrementSuccess(wf.ID)
	return result, nil
}

func (re *ReplayEngine) dryRun(wf Workflow, steps []Step, params ReplayParams, result *ReplayResult) (*ReplayResult, error) {
	var stepResults []StepResult
	for _, step := range steps {
		substituted := substituteVars(step.ArgsTemplate, params)
		stepResults = append(stepResults, StepResult{
			StepOrder: step.StepOrder,
			Status:    "dry_run",
			Result:    fmt.Sprintf("[DRY RUN] Would call %s with args: %s", step.ToolCall, substituted),
		})
	}
	result.Outcome = "dry_run"
	result.StepsCompleted = len(steps)
	result.StepResults = stepResults
	result.Notes = "Dry run completed — no actions were executed"
	return result, nil
}

func (re *ReplayEngine) finalizeExecution(executionID string, result *ReplayResult) {
	resultsJSON, _ := json.Marshal(result.StepResults)
	re.store.CompleteExecution(executionID, result.Outcome, result.StepsCompleted, nil, result.Notes)
	// Also update step_results directly
	re.store.db.Exec(`UPDATE workflow_executions SET step_results = ? WHERE id = ?`, string(resultsJSON), executionID)
}

// SubstituteVarsPublic is the exported version of substituteVars for use by other packages.
func SubstituteVarsPublic(template string, params ReplayParams) string {
	return substituteVars(template, params)
}

// substituteVars replaces {{variable}} placeholders with actual values from ReplayParams.
func substituteVars(template string, params ReplayParams) string {
	if template == "" {
		return ""
	}

	result := template
	result = strings.ReplaceAll(result, "{{env}}", params.Env)
	result = strings.ReplaceAll(result, "{{namespace}}", params.Namespace)

	for k, v := range params.Variables {
		result = strings.ReplaceAll(result, "{{"+k+"}}", v)
	}

	return result
}

func matchesExpected(actual, expected string) bool {
	// Try regex first
	re, err := regexp.Compile(expected)
	if err == nil {
		return re.MatchString(actual)
	}
	// Fall back to substring match
	return strings.Contains(strings.ToLower(actual), strings.ToLower(expected))
}

func resolveSuccessBranch(onSuccess string, currentIdx, totalSteps int) int {
	switch {
	case onSuccess == "" || onSuccess == "next":
		return currentIdx + 1
	case onSuccess == "done":
		return -1
	case strings.HasPrefix(onSuccess, "goto:"):
		var n int
		fmt.Sscanf(onSuccess, "goto:%d", &n)
		if n >= 1 && n <= totalSteps {
			return n - 1 // convert 1-based to 0-based
		}
		return currentIdx + 1
	default:
		return currentIdx + 1
	}
}

func resolveFailureBranch(onFailure string, currentIdx, totalSteps int) int {
	switch {
	case onFailure == "" || onFailure == "abort":
		return -1
	case onFailure == "skip":
		return currentIdx + 1
	case strings.HasPrefix(onFailure, "goto:"):
		var n int
		fmt.Sscanf(onFailure, "goto:%d", &n)
		if n >= 1 && n <= totalSteps {
			return n - 1
		}
		return -1
	case strings.HasPrefix(onFailure, "retry:"):
		return currentIdx // retry same step (caller should add retry count logic)
	default:
		return -1
	}
}
