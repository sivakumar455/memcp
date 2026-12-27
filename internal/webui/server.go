package webui

import (
	"embed"
	"encoding/json"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/sivakumar455/memcp/internal/config"
	"github.com/sivakumar455/memcp/internal/evolution"
	"github.com/sivakumar455/memcp/internal/evolution/causal"
	"github.com/sivakumar455/memcp/internal/memory"
	"github.com/sivakumar455/memcp/internal/persona"
	"github.com/sivakumar455/memcp/internal/workflow"
)

//go:embed templates/*
var templateFS embed.FS

//go:embed static/*
var staticFS embed.FS

// Server holds the dependencies for the web dashboard.
type Server struct {
	cfg        *config.Config
	store      *memory.Store
	persona   *persona.Loader
	evoEngine *evolution.Engine
	workflows *workflow.Store
	mux       *http.ServeMux
	tmpl      *template.Template
}

// NewServer creates a new web dashboard server.
func NewServer(cfg *config.Config, store *memory.Store) (*Server, error) {
	s := &Server{
		cfg:   cfg,
		store: store,
		mux:   http.NewServeMux(),
	}

	funcMap := template.FuncMap{
		"timeAgo":     timeSince,
		"truncate":    truncateStr,
		"formatTime":  formatTime,
		"priorityCSS": priorityCSS,
		"statusCSS":   statusCSS,
		"importLabel": importanceLabel,
		"json":        toJSON,
		"add":         func(a, b int) int { return a + b },
		"sub":         func(a, b int) int { return a - b },
		"multiply":    func(a, b float64) float64 { return a * b },
		"split": func(s string) []string {
			var result []string
			for _, p := range strings.Split(s, ",") {
				p = strings.TrimSpace(p)
				if p != "" {
					result = append(result, p)
				}
			}
			return result
		},
	}

	tmpl, err := template.New("").Funcs(funcMap).ParseFS(templateFS,
		"templates/index.html",
		"templates/partials.html",
	)
	if err != nil {
		return nil, fmt.Errorf("parsing templates: %w", err)
	}
	s.tmpl = tmpl

	s.mux.Handle("/static/", http.FileServer(http.FS(staticFS)))

	// Page routes
	s.mux.HandleFunc("/", s.handleIndex)

	// HTMX partial routes
	s.mux.HandleFunc("/api/overview", s.handleOverview)
	s.mux.HandleFunc("/api/tasks", s.handleTasks)
	s.mux.HandleFunc("/api/timeline", s.handleTimeline)
	s.mux.HandleFunc("/api/findings", s.handleFindings)
	s.mux.HandleFunc("/api/sessions", s.handleSessions)
	s.mux.HandleFunc("/api/evolution", s.handleEvolution)
	s.mux.HandleFunc("/api/profile", s.handleProfile)
	s.mux.HandleFunc("/api/persona", s.handlePersona)

	// JSON API routes for actions
	s.mux.HandleFunc("POST /api/tasks/{id}/action", s.handleTaskAction)

	// Phase 2: Draft review endpoints
	s.mux.HandleFunc("/api/drafts", s.handleDrafts)
	s.mux.HandleFunc("/api/drafts/{id}", s.handleDraftDetail)
	s.mux.HandleFunc("POST /api/drafts/{id}/approve", s.handleDraftApprove)
	s.mux.HandleFunc("POST /api/drafts/{id}/reject", s.handleDraftReject)

	// Phase 3: Workflow endpoints
	s.mux.HandleFunc("/api/workflows", s.handleWorkflows)
	s.mux.HandleFunc("/api/workflows/{name}", s.handleWorkflowDetail)
	s.mux.HandleFunc("/api/workflows/{name}/executions", s.handleWorkflowExecutions)
	s.mux.HandleFunc("POST /api/workflows/{name}/replay", s.handleWorkflowReplay)

	// Phase 4: Deep Evolution endpoints
	s.mux.HandleFunc("/api/causal", s.handleCausalPatterns)
	s.mux.HandleFunc("/api/confidence", s.handleConfidence)
	s.mux.HandleFunc("/api/evolution-diff", s.handleEvolutionDiff)

	return s, nil
}

// SetPersona injects the persona loader for live persona viewing.
func (s *Server) SetPersona(p *persona.Loader) { s.persona = p }

// SetEvolution injects the evolution engine for stats and force-trigger.
func (s *Server) SetEvolution(e *evolution.Engine) { s.evoEngine = e }

// SetWorkflows injects the workflow store for workflow dashboard access.
func (s *Server) SetWorkflows(wf *workflow.Store) { s.workflows = wf }

// Start runs the server on the specified address.
func (s *Server) Start(addr string) error {
	slog.Info("dashboard running", "url", fmt.Sprintf("http://%s", addr))
	return http.ListenAndServe(addr, s.mux)
}

// --- Page Handler ---

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html")
	if err := s.tmpl.ExecuteTemplate(w, "index.html", nil); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

// --- Overview Panel ---

type OverviewData struct {
	FindingsCount    int
	PermanentCount   int
	SessionsCount    int
	ToolCallsCount   int
	EvolutionsCount  int
	TasksPending     int
	TasksTotal       int
	DraftsCount      int
	WorkflowsCount   int
	CausalCount      int
	AntiPatternCount int
	DBSizeKB         int64
	LastEvolution    string
	TopTools         []memory.ToolCallStat
}

func (s *Server) handleOverview(w http.ResponseWriter, r *http.Request) {
	stats := s.store.GetStats()

	tasksPending := 0
	tasksTotal := 0
	draftsCount := 0

	workflowsCount := 0
	if s.workflows != nil {
		workflowsCount, _ = s.workflows.WorkflowCount()
	}

	causalCount := 0
	antiPatternCount := 0
	if s.evoEngine != nil && s.evoEngine.CausalStore != nil {
		causalCount, _ = s.evoEngine.CausalStore.Count()
		antiPatternCount, _ = s.evoEngine.CausalStore.CountByType(causal.PatternAnti)
	}

	dbSize, _ := s.store.GetDBSize()

	lastEvo := "Never"
	if t, err := s.store.GetLastEvolutionTime(); err == nil && !t.IsZero() {
		lastEvo = timeSince(t)
	}

	data := OverviewData{
		FindingsCount:    stats.Findings,
		PermanentCount:   stats.PermanentFindings,
		SessionsCount:    stats.Sessions,
		ToolCallsCount:   stats.ToolCalls,
		EvolutionsCount:  stats.Evolutions,
		TasksPending:     tasksPending,
		TasksTotal:       tasksTotal,
		DraftsCount:      draftsCount,
		WorkflowsCount:   workflowsCount,
		CausalCount:      causalCount,
		AntiPatternCount: antiPatternCount,
		DBSizeKB:         dbSize / 1024,
		LastEvolution:    lastEvo,
		TopTools:         stats.TopTools,
	}

	s.renderPartial(w, "overview", data)
}

// --- Task Queue Panel ---

type TasksData struct {
	Filter string
}

func (s *Server) handleTasks(w http.ResponseWriter, r *http.Request) {
	s.renderPartial(w, "tasks", TasksData{Filter: "pending"})
}

func (s *Server) handleTaskAction(w http.ResponseWriter, r *http.Request) {
	writeJSONErr(w, http.StatusGone, "daemon tasks moved out of memcp")
}

// --- Timeline Panel ---

type TimelineEntry struct {
	Type      string // "tool_call", "finding", "task", "evolution"
	Icon      string
	Title     string
	Detail    string
	TimeAgo   string
	Timestamp time.Time
	CSS       string
}

type TimelineData struct {
	Entries []TimelineEntry
}

func (s *Server) handleTimeline(w http.ResponseWriter, r *http.Request) {
	var entries []TimelineEntry

	// Recent tool calls
	if calls, err := s.store.GetRecentToolCalls("", 15); err == nil {
		for _, tc := range calls {
			entries = append(entries, TimelineEntry{
				Type:      "tool_call",
				Icon:      "wrench",
				Title:     tc.ToolName,
				Detail:    truncateStr(tc.ArgsSummary, 80),
				TimeAgo:   timeSince(tc.CreatedAt),
				Timestamp: tc.CreatedAt,
				CSS:       "timeline-tool",
			})
		}
	}

	// Recent findings
	if findings, err := s.store.ListFindings(10, 0); err == nil {
		for _, f := range findings {
			entries = append(entries, TimelineEntry{
				Type:      "finding",
				Icon:      "brain",
				Title:     f.Key,
				Detail:    truncateStr(f.Content, 80),
				TimeAgo:   timeSince(f.UpdatedAt),
				Timestamp: f.UpdatedAt,
				CSS:       "timeline-finding",
			})
		}
	}

	// Recent evolutions
	if evos, err := s.store.GetRecentEvolutions(5); err == nil {
		for _, e := range evos {
			entries = append(entries, TimelineEntry{
				Type:      "evolution",
				Icon:      "dna",
				Title:     fmt.Sprintf("Evolution: %s", e.TargetFile),
				Detail:    truncateStr(e.ContentAdded, 80),
				TimeAgo:   timeSince(e.CreatedAt),
				Timestamp: e.CreatedAt,
				CSS:       "timeline-evo",
			})
		}
	}

	// Sort by timestamp descending
	for i := 0; i < len(entries); i++ {
		for j := i + 1; j < len(entries); j++ {
			if entries[j].Timestamp.After(entries[i].Timestamp) {
				entries[i], entries[j] = entries[j], entries[i]
			}
		}
	}

	// Cap at 30
	if len(entries) > 30 {
		entries = entries[:30]
	}

	s.renderPartial(w, "timeline", TimelineData{Entries: entries})
}

// --- Findings Panel ---

type FindingsData struct {
	Findings []*memory.Finding
	Total    int
	Query    string
	Page     int
	PageSize int
	HasPrev  bool
	HasNext  bool
}

func (s *Server) handleFindings(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query().Get("q")
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 {
		page = 1
	}
	pageSize := 20
	offset := (page - 1) * pageSize

	var findings []*memory.Finding
	var err error

	if query != "" {
		findings, err = s.store.SearchFindings(query, 100)
		if err != nil {
			findings = nil
		}
		// Manual pagination on search results
		total := len(findings)
		end := offset + pageSize
		if end > total {
			end = total
		}
		if offset < total {
			findings = findings[offset:end]
		} else {
			findings = nil
		}
	} else {
		findings, err = s.store.ListFindings(pageSize, offset)
		if err != nil {
			findings = nil
		}
	}

	total, _ := s.store.CountFindings()

	data := FindingsData{
		Findings: findings,
		Total:    total,
		Query:    query,
		Page:     page,
		PageSize: pageSize,
		HasPrev:  page > 1,
		HasNext:  offset+pageSize < total,
	}
	s.renderPartial(w, "findings", data)
}

// --- Sessions Panel ---

type SessionsData struct {
	Sessions []*memory.Session
	Total    int
}

func (s *Server) handleSessions(w http.ResponseWriter, r *http.Request) {
	sessions, err := s.store.ListSessions()
	if err != nil {
		sessions = nil
	}
	total, _ := s.store.CountSessions()
	s.renderPartial(w, "sessions", SessionsData{Sessions: sessions, Total: total})
}

// --- Evolution Panel ---

type EvolutionData struct {
	Evolutions []*memory.SoulEvolution
	Total      int
	LastRun    string
}

func (s *Server) handleEvolution(w http.ResponseWriter, r *http.Request) {
	evos, err := s.store.GetRecentEvolutions(20)
	if err != nil {
		evos = nil
	}
	total, _ := s.store.CountEvolutions()
	lastRun := "Never"
	if t, err := s.store.GetLastEvolutionTime(); err == nil && !t.IsZero() {
		lastRun = formatTime(t)
	}
	s.renderPartial(w, "evolution", EvolutionData{Evolutions: evos, Total: total, LastRun: lastRun})
}

// --- Profile Panel ---

type ProfileData struct {
	Entries []*memory.ProfileEntry
	Stats   memory.Stats
}

func (s *Server) handleProfile(w http.ResponseWriter, r *http.Request) {
	entries, _ := s.store.GetAllProfile(50)
	stats := s.store.GetStats()
	s.renderPartial(w, "profile", ProfileData{Entries: entries, Stats: stats})
}

// --- Persona Panel ---

type PersonaData struct {
	SoulText          string
	IdentityText      string
	IdentityEvolved   string
	MemoryEvolvedText string
}

func (s *Server) handlePersona(w http.ResponseWriter, r *http.Request) {
	data := PersonaData{}
	soulDir := s.cfg.Persona.SoulDir

	if b, err := os.ReadFile(filepath.Join(soulDir, "SOUL.md")); err == nil {
		data.SoulText = string(b)
	}
	if b, err := os.ReadFile(filepath.Join(soulDir, "IDENTITY.md")); err == nil {
		data.IdentityText = string(b)
	}
	if b, err := os.ReadFile(filepath.Join(soulDir, "IDENTITY.evolved.md")); err == nil {
		data.IdentityEvolved = string(b)
	}
	if b, err := os.ReadFile(filepath.Join(soulDir, "MEMORY.evolved.md")); err == nil {
		data.MemoryEvolvedText = string(b)
	} else {
		data.MemoryEvolvedText = "(No evolved memory yet)"
	}

	s.renderPartial(w, "persona", data)
}

// --- Draft Review Panel (daemon removed) ---

func (s *Server) handleDrafts(w http.ResponseWriter, r *http.Request) {
	s.renderPartial(w, "drafts", struct{ Count int }{})
}

func (s *Server) handleDraftDetail(w http.ResponseWriter, r *http.Request) {
	s.renderPartial(w, "draft_detail", struct{ Found bool }{})
}

func (s *Server) handleDraftApprove(w http.ResponseWriter, r *http.Request) {
	writeJSONErr(w, http.StatusGone, "daemon drafts moved out of memcp")
}

func (s *Server) handleDraftReject(w http.ResponseWriter, r *http.Request) {
	writeJSONErr(w, http.StatusGone, "daemon drafts moved out of memcp")
}

func writeJSONErr(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// --- Helpers ---

func (s *Server) renderPartial(w http.ResponseWriter, name string, data interface{}) {
	w.Header().Set("Content-Type", "text/html")
	if err := s.tmpl.ExecuteTemplate(w, name, data); err != nil {
		slog.Error("template error", "template", name, "error", err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func timeSince(t time.Time) string {
	if t.IsZero() {
		return "never"
	}
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
}

func truncateStr(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen-3] + "..."
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return "—"
	}
	return t.Format("Jan 02 15:04")
}

func priorityCSS(p string) string {
	switch strings.ToLower(p) {
	case "critical":
		return "priority-critical"
	case "high":
		return "priority-high"
	case "low":
		return "priority-low"
	default:
		return "priority-normal"
	}
}

func statusCSS(s string) string {
	switch strings.ToLower(s) {
	case "pending":
		return "status-pending"
	case "in_progress":
		return "status-progress"
	case "completed":
		return "status-completed"
	case "dismissed":
		return "status-dismissed"
	case "snoozed":
		return "status-snoozed"
	default:
		return ""
	}
}

func importanceLabel(imp int) string {
	switch imp {
	case 0:
		return "transient"
	case 2:
		return "permanent"
	default:
		return "normal"
	}
}

func toJSON(v interface{}) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// --- Workflow Dashboard Handlers ---

type WorkflowsData struct {
	Workflows []workflow.Workflow
	Domain    string
	Total     int
}

type WorkflowDetailData struct {
	Workflow   workflow.Workflow
	Steps     []workflow.Step
	Executions []workflow.Execution
}

func (s *Server) handleWorkflows(w http.ResponseWriter, r *http.Request) {
	if s.workflows == nil {
		s.renderPartial(w, "workflows", WorkflowsData{})
		return
	}

	domain := r.URL.Query().Get("domain")
	wfs, err := s.workflows.ListWorkflows(domain, 50)
	if err != nil {
		slog.Error("listing workflows", "error", err)
	}

	total, _ := s.workflows.WorkflowCount()

	s.renderPartial(w, "workflows", WorkflowsData{
		Workflows: wfs,
		Domain:    domain,
		Total:     total,
	})
}

func (s *Server) handleWorkflowDetail(w http.ResponseWriter, r *http.Request) {
	if s.workflows == nil {
		http.Error(w, "workflow system not available", http.StatusServiceUnavailable)
		return
	}

	name := r.PathValue("name")
	wf, err := s.workflows.GetWorkflow(name)
	if err != nil || wf == nil {
		http.Error(w, "workflow not found", http.StatusNotFound)
		return
	}

	steps, _ := s.workflows.GetSteps(wf.ID)
	execs, _ := s.workflows.ListExecutions(wf.ID, 10)

	s.renderPartial(w, "workflow_detail", WorkflowDetailData{
		Workflow:   *wf,
		Steps:     steps,
		Executions: execs,
	})
}

func (s *Server) handleWorkflowExecutions(w http.ResponseWriter, r *http.Request) {
	if s.workflows == nil {
		http.Error(w, "workflow system not available", http.StatusServiceUnavailable)
		return
	}

	name := r.PathValue("name")
	wf, err := s.workflows.GetWorkflow(name)
	if err != nil || wf == nil {
		http.Error(w, "workflow not found", http.StatusNotFound)
		return
	}

	execs, _ := s.workflows.ListExecutions(wf.ID, 20)
	s.renderPartial(w, "workflow_executions", execs)
}

func (s *Server) handleWorkflowReplay(w http.ResponseWriter, r *http.Request) {
	if s.workflows == nil {
		http.Error(w, "workflow system not available", http.StatusServiceUnavailable)
		return
	}

	name := r.PathValue("name")
	wf, err := s.workflows.GetWorkflow(name)
	if err != nil || wf == nil {
		http.Error(w, "workflow not found", http.StatusNotFound)
		return
	}

	steps, _ := s.workflows.GetSteps(wf.ID)

	params := workflow.ReplayParams{
		Env:       r.FormValue("env"),
		Namespace: r.FormValue("namespace"),
		DryRun:    true,
	}

	replayEngine := workflow.NewReplayEngine(s.workflows)
	result, err := replayEngine.Replay(*wf, steps, params, nil)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	s.renderPartial(w, "workflow_replay_result", result)
}

// --- Phase 4: Deep Evolution Handlers ---

type CausalData struct {
	IfThen      []causal.CausalPattern
	Resolution  []causal.CausalPattern
	Correlation []causal.CausalPattern
	Anti        []causal.CausalPattern
	TotalCount  int
}

func (s *Server) handleCausalPatterns(w http.ResponseWriter, r *http.Request) {
	if s.evoEngine == nil || s.evoEngine.CausalStore == nil {
		s.renderPartial(w, "causal_patterns", CausalData{})
		return
	}

	filterType := r.URL.Query().Get("type")

	var data CausalData
	data.TotalCount, _ = s.evoEngine.CausalStore.Count()

	switch filterType {
	case "if_then":
		data.IfThen, _ = s.evoEngine.CausalStore.ListByType(causal.PatternIfThen, 30)
	case "resolution":
		data.Resolution, _ = s.evoEngine.CausalStore.ListByType(causal.PatternResolution, 30)
	case "correlation":
		data.Correlation, _ = s.evoEngine.CausalStore.ListByType(causal.PatternCorrelation, 30)
	case "anti_pattern":
		data.Anti, _ = s.evoEngine.CausalStore.ListByType(causal.PatternAnti, 30)
	default:
		data.IfThen, _ = s.evoEngine.CausalStore.ListByType(causal.PatternIfThen, 15)
		data.Resolution, _ = s.evoEngine.CausalStore.ListByType(causal.PatternResolution, 15)
		data.Correlation, _ = s.evoEngine.CausalStore.ListByType(causal.PatternCorrelation, 10)
		data.Anti, _ = s.evoEngine.CausalStore.ListByType(causal.PatternAnti, 10)
	}

	s.renderPartial(w, "causal_patterns", data)
}

type ConfidenceData struct {
	Scores []causal.DomainConfidence
}

func (s *Server) handleConfidence(w http.ResponseWriter, r *http.Request) {
	if s.evoEngine == nil || s.evoEngine.Confidence == nil {
		s.renderPartial(w, "confidence_scores", ConfidenceData{})
		return
	}

	scores, _ := s.evoEngine.Confidence.CalculateDomainConfidence()
	s.renderPartial(w, "confidence_scores", ConfidenceData{Scores: scores})
}

type EvoDiffData struct {
	Diff      *causal.EvolutionDiff
	Snapshots []causal.EvolutionSnapshot
	HasDiff   bool
}

func (s *Server) handleEvolutionDiff(w http.ResponseWriter, r *http.Request) {
	if s.evoEngine == nil || s.evoEngine.DiffStore == nil {
		s.renderPartial(w, "evolution_diff", EvoDiffData{})
		return
	}

	diff, err := s.evoEngine.DiffStore.LatestDiff()
	snaps, _ := s.evoEngine.DiffStore.ListSnapshots(10)

	data := EvoDiffData{
		Diff:      diff,
		Snapshots: snaps,
		HasDiff:   err == nil && diff != nil,
	}

	s.renderPartial(w, "evolution_diff", data)
}
