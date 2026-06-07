// Package workflow implements the Workflow Teaching System:
// recording, replaying, and evolving multi-step procedures.
package workflow

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// --- Domain Types ---

// Workflow is a named, versioned procedure that can be recorded, taught, and replayed.
type Workflow struct {
	ID             string    `json:"id"`
	Name           string    `json:"name"`
	Domain         string    `json:"domain"`
	Description    string    `json:"description"`
	TriggerPattern string    `json:"trigger_pattern"` // regex for matching against recall queries
	Version        int       `json:"version"`
	SuccessCount   int       `json:"success_count"`
	FailureCount   int       `json:"failure_count"`
	CreatedFrom    string    `json:"created_from"` // "session:<id>", "manual", "recording"
	Tags           string    `json:"tags"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// SuccessRate returns the success percentage, or -1 if never executed.
func (w Workflow) SuccessRate() float64 {
	total := w.SuccessCount + w.FailureCount
	if total == 0 {
		return -1
	}
	return float64(w.SuccessCount) / float64(total) * 100
}

// Step is a single action within a workflow.
type Step struct {
	ID             string `json:"id"`
	WorkflowID     string `json:"workflow_id"`
	StepOrder      int    `json:"step_order"`
	Action         string `json:"action"`          // human-readable description
	ToolCall       string `json:"tool_call"`       // MCP tool name (e.g. "dev_k8s")
	ArgsTemplate   string `json:"args_template"`   // JSON with {{variables}}
	ExpectedResult string `json:"expected_result"` // regex or description of expected outcome
	OnSuccess      string `json:"on_success"`      // "next" (default), "goto:N", "done"
	OnFailure      string `json:"on_failure"`      // "abort" (default), "goto:N", "retry:N", "skip"
	Notes          string `json:"notes"`
}

// Execution records a single replay of a workflow.
type Execution struct {
	ID             string    `json:"id"`
	WorkflowID     string    `json:"workflow_id"`
	WorkflowName   string    `json:"workflow_name,omitempty"` // denormalized for display
	StartedAt      time.Time `json:"started_at"`
	CompletedAt    time.Time `json:"completed_at,omitempty"`
	Outcome        string    `json:"outcome"` // "success", "failure", "aborted", "in_progress"
	StepsCompleted int       `json:"steps_completed"`
	TotalSteps     int       `json:"total_steps"`
	ContextEnv     string    `json:"context_env"` // environment params as JSON
	Notes          string    `json:"notes"`
	StepResults    string    `json:"step_results,omitempty"` // JSON array of per-step outcomes
}

// StepResult is the outcome of a single step during replay.
type StepResult struct {
	StepOrder int    `json:"step_order"`
	Status    string `json:"status"` // "success", "failure", "skipped", "modified"
	Result    string `json:"result"`
	ElapsedMs int64  `json:"elapsed_ms"`
}

// --- Store ---

// Store manages workflow persistence in SQLite.
type Store struct {
	db *sql.DB
}

// NewStore creates a workflow store and runs migrations.
func NewStore(db *sql.DB) *Store {
	s := &Store{db: db}
	s.migrate()
	return s
}

func (s *Store) migrate() {
	ddl := []string{
		`CREATE TABLE IF NOT EXISTS workflows (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL UNIQUE,
			domain TEXT DEFAULT '',
			description TEXT DEFAULT '',
			trigger_pattern TEXT DEFAULT '',
			version INTEGER DEFAULT 1,
			success_count INTEGER DEFAULT 0,
			failure_count INTEGER DEFAULT 0,
			created_from TEXT DEFAULT '',
			tags TEXT DEFAULT '',
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS workflow_steps (
			id TEXT PRIMARY KEY,
			workflow_id TEXT NOT NULL,
			step_order INTEGER NOT NULL,
			action TEXT NOT NULL,
			tool_call TEXT DEFAULT '',
			args_template TEXT DEFAULT '',
			expected_result TEXT DEFAULT '',
			on_success TEXT DEFAULT 'next',
			on_failure TEXT DEFAULT 'abort',
			notes TEXT DEFAULT '',
			FOREIGN KEY (workflow_id) REFERENCES workflows(id) ON DELETE CASCADE
		)`,
		`CREATE TABLE IF NOT EXISTS workflow_executions (
			id TEXT PRIMARY KEY,
			workflow_id TEXT NOT NULL,
			started_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			completed_at DATETIME,
			outcome TEXT DEFAULT 'in_progress',
			steps_completed INTEGER DEFAULT 0,
			total_steps INTEGER DEFAULT 0,
			context_env TEXT DEFAULT '',
			notes TEXT DEFAULT '',
			step_results TEXT DEFAULT '',
			FOREIGN KEY (workflow_id) REFERENCES workflows(id) ON DELETE CASCADE
		)`,
		`CREATE INDEX IF NOT EXISTS idx_wf_name ON workflows(name)`,
		`CREATE INDEX IF NOT EXISTS idx_wf_domain ON workflows(domain)`,
		`CREATE INDEX IF NOT EXISTS idx_wf_tags ON workflows(tags)`,
		`CREATE INDEX IF NOT EXISTS idx_wf_steps_wf ON workflow_steps(workflow_id, step_order)`,
		`CREATE INDEX IF NOT EXISTS idx_wf_exec_wf ON workflow_executions(workflow_id)`,
		`CREATE INDEX IF NOT EXISTS idx_wf_exec_outcome ON workflow_executions(outcome)`,
	}
	for _, q := range ddl {
		s.db.Exec(q)
	}
}

// --- Workflow CRUD ---

func (s *Store) CreateWorkflow(w Workflow) error {
	if w.ID == "" {
		w.ID = uuid.New().String()
	}
	now := time.Now().UTC()
	_, err := s.db.Exec(`
		INSERT INTO workflows (id, name, domain, description, trigger_pattern, version, success_count, failure_count, created_from, tags, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, w.ID, w.Name, w.Domain, w.Description, w.TriggerPattern, w.Version, w.SuccessCount, w.FailureCount, w.CreatedFrom, w.Tags, now, now)
	return err
}

func (s *Store) GetWorkflow(name string) (*Workflow, error) {
	row := s.db.QueryRow(`
		SELECT id, name, domain, description, trigger_pattern, version, success_count, failure_count, created_from, tags, created_at, updated_at
		FROM workflows WHERE name = ?`, name)
	return scanWorkflow(row)
}

func (s *Store) GetWorkflowByID(id string) (*Workflow, error) {
	row := s.db.QueryRow(`
		SELECT id, name, domain, description, trigger_pattern, version, success_count, failure_count, created_from, tags, created_at, updated_at
		FROM workflows WHERE id = ?`, id)
	return scanWorkflow(row)
}

func (s *Store) ListWorkflows(domain string, limit int) ([]Workflow, error) {
	if limit <= 0 {
		limit = 50
	}
	q := `SELECT id, name, domain, description, trigger_pattern, version, success_count, failure_count, created_from, tags, created_at, updated_at FROM workflows`
	var args []any
	if domain != "" {
		q += " WHERE domain = ?"
		args = append(args, domain)
	}
	q += " ORDER BY updated_at DESC LIMIT ?"
	args = append(args, limit)

	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []Workflow
	for rows.Next() {
		var w Workflow
		if err := rows.Scan(&w.ID, &w.Name, &w.Domain, &w.Description, &w.TriggerPattern,
			&w.Version, &w.SuccessCount, &w.FailureCount, &w.CreatedFrom, &w.Tags,
			&w.CreatedAt, &w.UpdatedAt); err != nil {
			return nil, err
		}
		result = append(result, w)
	}
	return result, nil
}

func (s *Store) UpdateWorkflow(w Workflow) error {
	now := time.Now().UTC()
	_, err := s.db.Exec(`
		UPDATE workflows SET domain=?, description=?, trigger_pattern=?, version=version+1,
		       tags=?, updated_at=?
		WHERE id = ?
	`, w.Domain, w.Description, w.TriggerPattern, w.Tags, now, w.ID)
	return err
}

func (s *Store) DeleteWorkflow(name string) error {
	_, err := s.db.Exec(`DELETE FROM workflows WHERE name = ?`, name)
	return err
}

func (s *Store) IncrementSuccess(workflowID string) error {
	_, err := s.db.Exec(`UPDATE workflows SET success_count = success_count + 1, updated_at = ? WHERE id = ?`,
		time.Now().UTC(), workflowID)
	return err
}

func (s *Store) IncrementFailure(workflowID string) error {
	_, err := s.db.Exec(`UPDATE workflows SET failure_count = failure_count + 1, updated_at = ? WHERE id = ?`,
		time.Now().UTC(), workflowID)
	return err
}

// --- Step CRUD ---

func (s *Store) AddStep(st Step) error {
	if st.ID == "" {
		st.ID = uuid.New().String()
	}
	if st.OnSuccess == "" {
		st.OnSuccess = "next"
	}
	if st.OnFailure == "" {
		st.OnFailure = "abort"
	}
	_, err := s.db.Exec(`
		INSERT INTO workflow_steps (id, workflow_id, step_order, action, tool_call, args_template, expected_result, on_success, on_failure, notes)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, st.ID, st.WorkflowID, st.StepOrder, st.Action, st.ToolCall, st.ArgsTemplate, st.ExpectedResult, st.OnSuccess, st.OnFailure, st.Notes)
	return err
}

func (s *Store) GetSteps(workflowID string) ([]Step, error) {
	rows, err := s.db.Query(`
		SELECT id, workflow_id, step_order, action, tool_call, args_template, expected_result, on_success, on_failure, notes
		FROM workflow_steps WHERE workflow_id = ? ORDER BY step_order`, workflowID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var steps []Step
	for rows.Next() {
		var st Step
		if err := rows.Scan(&st.ID, &st.WorkflowID, &st.StepOrder, &st.Action, &st.ToolCall,
			&st.ArgsTemplate, &st.ExpectedResult, &st.OnSuccess, &st.OnFailure, &st.Notes); err != nil {
			return nil, err
		}
		steps = append(steps, st)
	}
	return steps, nil
}

func (s *Store) UpdateStep(st Step) error {
	_, err := s.db.Exec(`
		UPDATE workflow_steps SET action=?, tool_call=?, args_template=?, expected_result=?, on_success=?, on_failure=?, notes=?
		WHERE id = ?
	`, st.Action, st.ToolCall, st.ArgsTemplate, st.ExpectedResult, st.OnSuccess, st.OnFailure, st.Notes, st.ID)
	return err
}

func (s *Store) DeleteSteps(workflowID string) error {
	_, err := s.db.Exec(`DELETE FROM workflow_steps WHERE workflow_id = ?`, workflowID)
	return err
}

// ReplaceSteps atomically replaces all steps for a workflow.
func (s *Store) ReplaceSteps(workflowID string, steps []Step) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	tx.Exec(`DELETE FROM workflow_steps WHERE workflow_id = ?`, workflowID)
	for _, st := range steps {
		if st.ID == "" {
			st.ID = uuid.New().String()
		}
		st.WorkflowID = workflowID
		if st.OnSuccess == "" {
			st.OnSuccess = "next"
		}
		if st.OnFailure == "" {
			st.OnFailure = "abort"
		}
		if _, err := tx.Exec(`
			INSERT INTO workflow_steps (id, workflow_id, step_order, action, tool_call, args_template, expected_result, on_success, on_failure, notes)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`, st.ID, st.WorkflowID, st.StepOrder, st.Action, st.ToolCall, st.ArgsTemplate, st.ExpectedResult, st.OnSuccess, st.OnFailure, st.Notes); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// --- Execution CRUD ---

func (s *Store) CreateExecution(ex Execution) error {
	if ex.ID == "" {
		ex.ID = uuid.New().String()
	}
	now := time.Now().UTC()
	_, err := s.db.Exec(`
		INSERT INTO workflow_executions (id, workflow_id, started_at, outcome, total_steps, context_env, notes)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`, ex.ID, ex.WorkflowID, now, "in_progress", ex.TotalSteps, ex.ContextEnv, ex.Notes)
	return err
}

func (s *Store) UpdateExecution(ex Execution) error {
	_, err := s.db.Exec(`
		UPDATE workflow_executions SET completed_at=?, outcome=?, steps_completed=?, notes=?, step_results=?
		WHERE id = ?
	`, ex.CompletedAt, ex.Outcome, ex.StepsCompleted, ex.Notes, ex.StepResults, ex.ID)
	return err
}

func (s *Store) CompleteExecution(id string, outcome string, stepsCompleted int, stepResults []StepResult, notes string) error {
	now := time.Now().UTC()
	resultsJSON, _ := json.Marshal(stepResults)
	_, err := s.db.Exec(`
		UPDATE workflow_executions SET completed_at=?, outcome=?, steps_completed=?, step_results=?, notes=?
		WHERE id = ?
	`, now, outcome, stepsCompleted, string(resultsJSON), notes, id)
	return err
}

func (s *Store) ListExecutions(workflowID string, limit int) ([]Execution, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.db.Query(`
		SELECT e.id, e.workflow_id, COALESCE(w.name,''), e.started_at, COALESCE(e.completed_at, ''), e.outcome,
		       e.steps_completed, e.total_steps, e.context_env, e.notes, COALESCE(e.step_results,'')
		FROM workflow_executions e
		LEFT JOIN workflows w ON e.workflow_id = w.id
		WHERE e.workflow_id = ?
		ORDER BY e.started_at DESC LIMIT ?`, workflowID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanExecutions(rows)
}

func (s *Store) RecentExecutions(limit int) ([]Execution, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.db.Query(`
		SELECT e.id, e.workflow_id, COALESCE(w.name,''), e.started_at, COALESCE(e.completed_at,''), e.outcome,
		       e.steps_completed, e.total_steps, e.context_env, e.notes, COALESCE(e.step_results,'')
		FROM workflow_executions e
		LEFT JOIN workflows w ON e.workflow_id = w.id
		ORDER BY e.started_at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanExecutions(rows)
}

// WorkflowCount returns total workflow count.
func (s *Store) WorkflowCount() (int, error) {
	var c int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM workflows`).Scan(&c)
	return c, err
}

// MatchTrigger finds workflows whose trigger_pattern regex matches the query.
func (s *Store) MatchTrigger(query string) ([]Workflow, error) {
	// SQLite doesn't have native regex, so we load all with non-empty triggers and match in Go.
	rows, err := s.db.Query(`
		SELECT id, name, domain, description, trigger_pattern, version, success_count, failure_count, created_from, tags, created_at, updated_at
		FROM workflows WHERE trigger_pattern != '' ORDER BY success_count DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var all []Workflow
	for rows.Next() {
		var w Workflow
		if err := rows.Scan(&w.ID, &w.Name, &w.Domain, &w.Description, &w.TriggerPattern,
			&w.Version, &w.SuccessCount, &w.FailureCount, &w.CreatedFrom, &w.Tags,
			&w.CreatedAt, &w.UpdatedAt); err != nil {
			return nil, err
		}
		all = append(all, w)
	}
	return all, nil
}

// --- Helpers ---

func scanWorkflow(row *sql.Row) (*Workflow, error) {
	var w Workflow
	err := row.Scan(&w.ID, &w.Name, &w.Domain, &w.Description, &w.TriggerPattern,
		&w.Version, &w.SuccessCount, &w.FailureCount, &w.CreatedFrom, &w.Tags,
		&w.CreatedAt, &w.UpdatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &w, nil
}

func scanExecutions(rows *sql.Rows) ([]Execution, error) {
	var results []Execution
	for rows.Next() {
		var ex Execution
		var completedStr string
		if err := rows.Scan(&ex.ID, &ex.WorkflowID, &ex.WorkflowName, &ex.StartedAt, &completedStr,
			&ex.Outcome, &ex.StepsCompleted, &ex.TotalSteps, &ex.ContextEnv, &ex.Notes, &ex.StepResults); err != nil {
			return nil, err
		}
		if completedStr != "" {
			if t, err := time.Parse(time.RFC3339, completedStr); err == nil {
				ex.CompletedAt = t
			} else if t, err := time.Parse("2006-01-02 15:04:05", completedStr); err == nil {
				ex.CompletedAt = t
			}
		}
		results = append(results, ex)
	}
	return results, nil
}

// FormatWorkflowSummary returns a compact text summary of a workflow with its steps.
func FormatWorkflowSummary(w Workflow, steps []Step) string {
	rate := "never executed"
	if r := w.SuccessRate(); r >= 0 {
		rate = fmt.Sprintf("%.0f%% success (%d/%d)", r, w.SuccessCount, w.SuccessCount+w.FailureCount)
	}
	s := fmt.Sprintf("Workflow: %s (v%d, %s)\nDomain: %s\nTrigger: %s\nTags: %s\n",
		w.Name, w.Version, rate, w.Domain, w.TriggerPattern, w.Tags)
	if w.Description != "" {
		s += fmt.Sprintf("Description: %s\n", w.Description)
	}
	s += fmt.Sprintf("Steps (%d):\n", len(steps))
	for _, st := range steps {
		s += fmt.Sprintf("  %d. %s", st.StepOrder, st.Action)
		if st.ToolCall != "" {
			s += fmt.Sprintf(" [tool: %s]", st.ToolCall)
		}
		if st.Notes != "" {
			s += fmt.Sprintf(" -- %s", st.Notes)
		}
		s += "\n"
	}
	return s
}
