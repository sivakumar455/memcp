package engine

import (
	"fmt"
	"log/slog"

	"github.com/sivakumar455/memcp/internal/config"
	"github.com/sivakumar455/memcp/internal/embedding"
	"github.com/sivakumar455/memcp/internal/evolution"
	"github.com/sivakumar455/memcp/internal/evolution/causal"
	"github.com/sivakumar455/memcp/internal/memory"
	"github.com/sivakumar455/memcp/internal/persona"
	"github.com/sivakumar455/memcp/internal/session"
	"github.com/sivakumar455/memcp/internal/skills"
	"github.com/sivakumar455/memcp/internal/workflow"
)

// Engine is the central orchestrator for memcp. It owns all subsystems.
type Engine struct {
	Store        *memory.Store
	Sessions     *session.Manager
	MemMgr       *MemoryManager
	CtxBuilder   *ContextBuilder
	Persona      *persona.Loader
	Skills       *skills.Manager
	SkillRouter  *skills.Router
	SkillEvolver *skills.Evolver
	Profiler     *ProfileBuilder
	Cfg          *config.Config
	EvoEngine    *evolution.Engine
	Observer     *Observer
	Reindexer    *embedding.Reindexer
	Workflows    *workflow.Store
	WfRecorder   *workflow.Recorder
	WfReplay     *workflow.ReplayEngine
	WfMatcher    *workflow.Matcher

	// Extension hooks -- set by callers to inject custom behavior.
	OnSave        func(key, content, tags string, importance int) // called after each successful save
	TaskSummaryFn func() string                                  // injected to include task summaries in context

	saveCh chan struct{}
}

// New creates and initializes a new Engine.
func New(cfg *config.Config) (*Engine, error) {
	// Open SQLite store
	store, err := memory.NewStore(cfg.Memory.DBPath)
	if err != nil {
		return nil, fmt.Errorf("initializing store: %w", err)
	}

	// Initialize Embedding Provider
	var reindexer *embedding.Reindexer
	embedder, err := embedding.NewProvider(cfg.Memory.VectorSearch)
	if err != nil {
		slog.Error("failed to initialize embedding provider", "error", err)
	} else if embedder != nil {
		store.SetEmbedder(embedder)
		providerName := embedding.ProviderName(cfg.Memory.VectorSearch)
		adapter := newReindexAdapter(store)
		reindexer = embedding.NewReindexer(adapter, embedder, providerName)
		reindexer.DetectAndReindex()
	}

	// Initialize subsystems
	sessMgr := session.NewManager(store)
	memMgr := NewMemoryManager(store)
	ctxBuilder := NewContextBuilder(store, cfg.Context)
	personaLoader := persona.NewLoader(cfg.Persona.SoulDir, cfg.Persona.MaxCharsPerFile, cfg.Persona.TotalMaxChars)
	skillsMgr := skills.NewManager(cfg.Skills.Dir)
	profiler := NewProfileBuilder(store, cfg.Profile)

	// Load skills and build router
	loadedSkills, err := skillsMgr.LoadAll()
	if err != nil {
		slog.Warn("failed to load skills for router", "error", err)
		loadedSkills = nil
	}

	// Build tool prefix and tag mappings from config (if any)
	// The Router also merges mappings from skill frontmatter.
	toolPrefixes := make(map[string]string)
	tagMapping := make(map[string]string)
	// No config-level domain_routing is defined in SkillsConfig yet,
	// so we rely on skill frontmatter metadata for routing rules.

	skillRouter := skills.NewRouter(loadedSkills, toolPrefixes, tagMapping)
	skillEvolver := skills.NewEvolver(store, skillsMgr, cfg.Skills.MaxPatternsPerSkill)

	saveCh := make(chan struct{}, 10)
	evoEngine := evolution.NewEngine(cfg.Evolution, store, personaLoader, saveCh, skillEvolver)

	// Initialize workflow subsystem
	wfStore := workflow.NewStore(store.DB())
	wfRecorder := workflow.NewRecorder(wfStore, store)
	wfReplay := workflow.NewReplayEngine(wfStore)
	wfMatcher := workflow.NewMatcher(wfStore)

	e := &Engine{
		Store:        store,
		Sessions:     sessMgr,
		MemMgr:       memMgr,
		CtxBuilder:   ctxBuilder,
		Persona:      personaLoader,
		Skills:       skillsMgr,
		SkillRouter:  skillRouter,
		SkillEvolver: skillEvolver,
		Profiler:     profiler,
		Cfg:          cfg,
		EvoEngine:    evoEngine,
		Reindexer:    reindexer,
		Workflows:    wfStore,
		WfRecorder:   wfRecorder,
		WfReplay:     wfReplay,
		WfMatcher:    wfMatcher,
		saveCh:       saveCh,
	}

	e.EvoEngine.Start()

	slog.Info("memcp engine initialized", "db", cfg.Memory.DBPath)
	return e, nil
}

// NewObserverOnly creates a lightweight engine just for the Shim mode.
func NewObserverOnly(cfg *config.Config) (*Engine, error) {
	store, err := memory.NewStore(cfg.Memory.DBPath)
	if err != nil {
		return nil, fmt.Errorf("initializing store: %w", err)
	}

	// Initialize Embedding Provider for observer if enabled
	embedder, err := embedding.NewProvider(cfg.Memory.VectorSearch)
	if err == nil && embedder != nil {
		store.SetEmbedder(embedder)
		providerName := embedding.ProviderName(cfg.Memory.VectorSearch)
		adapter := newReindexAdapter(store)
		reindexer := embedding.NewReindexer(adapter, embedder, providerName)
		reindexer.DetectAndReindex()
	}

	memMgr := NewMemoryManager(store)
	sessMgr := session.NewManager(store)

	e := &Engine{
		Store:    store,
		Sessions: sessMgr,
		MemMgr:   memMgr,
		Cfg:      cfg,
	}

	slog.Info("memcp observer initialized", "db", cfg.Memory.DBPath)
	return e, nil
}

// Close shuts down the engine and releases resources.
func (e *Engine) Close() error {
	if e.EvoEngine != nil {
		e.EvoEngine.Stop()
	}
	if e.Store != nil {
		return e.Store.Close()
	}
	return nil
}

// Recall assembles tiered context for the given query and session.
func (e *Engine) Recall(query, sessionName string) (string, error) {
	sessionID := ""
	if sessionName != "" {
		// Try to resolve session by name
		sess, err := e.Sessions.Switch(sessionName)
		if err == nil {
			sessionID = sess.ID
		}
	}
	if sessionID == "" {
		// Use current session
		sess, err := e.Sessions.Current()
		if err != nil {
			return "", fmt.Errorf("resolving session: %w", err)
		}
		sessionID = sess.ID
	}

	// Load Tier 0 Persona context
	personaText, err := e.Persona.LoadForContext()
	if err != nil {
		slog.Warn("failed to load persona context", "error", err)
	}

	// Load Tier 0 Skills context
	skillsText, err := e.Skills.LoadForContext(e.Cfg.Skills.MaxCharsPerSkill, query, "")
	if err != nil {
		slog.Warn("failed to load skills context", "error", err)
	}

	// Load Tier 0 Profile context
	profileText := ""
	if e.Profiler != nil {
		profileText = e.Profiler.CompactProfile(0)
	}

	pendingTasks := ""
	if e.TaskSummaryFn != nil {
		pendingTasks = e.TaskSummaryFn()
	}

	// Tier 2.5: Workflow matching
	workflowText := ""
	if e.WfMatcher != nil {
		matches, err := e.WfMatcher.Match(query, 3)
		if err != nil {
			slog.Warn("workflow matching failed", "error", err)
		} else if len(matches) > 0 {
			workflowText = workflow.FormatForRecall(matches)
		}
	}

	// Anti-pattern warnings from causal analysis
	antiPatternText := ""
	if e.EvoEngine != nil && e.EvoEngine.CausalStore != nil {
		antiPatterns, err := e.EvoEngine.CausalStore.MatchForRecall(query, 5)
		if err != nil {
			slog.Warn("anti-pattern matching failed", "error", err)
		} else {
			var warnings []causal.CausalPattern
			for _, p := range antiPatterns {
				if p.Type == causal.PatternAnti {
					warnings = append(warnings, p)
				}
			}
			if len(warnings) > 0 {
				antiPatternText = causal.FormatAntiPatternsForRecall(warnings)
			}
		}
	}

	opts := BuildOptions{
		Query:           query,
		SessionID:       sessionID,
		ContextWindow:   e.Cfg.Memory.ContextWindow,
		PersonaText:     personaText,
		SkillsText:      skillsText,
		ProfileText:     profileText,
		PendingTasks:    pendingTasks,
		WorkflowText:    workflowText,
		AntiPatternText: antiPatternText,
	}

	result, err := e.CtxBuilder.Build(opts)
	if err != nil {
		return "", fmt.Errorf("building context: %w", err)
	}

	// Record the recall as a message in the session
	_ = e.Store.SaveMessage(sessionID, "system", fmt.Sprintf("[recall] query=%q", query))
	_ = e.Store.TouchSession(sessionID)

	return result, nil
}

// Save persists a finding through the ADD/UPDATE/NOOP pipeline.
func (e *Engine) Save(key, content, tags string, importance int, domain string) (*SaveResult, error) {
	sessionID := ""
	sess, err := e.Sessions.Current()
	if err == nil {
		sessionID = sess.ID
	}

	// Auto-classify domain via SkillRouter if not explicitly provided
	if domain == "" && e.SkillRouter != nil {
		domain = e.SkillRouter.Classify("", "", tags)
	}

	result, err := e.MemMgr.SaveExplicit(key, content, tags, importance, sessionID, domain, "manual")
	if err != nil {
		return nil, err
	}

	// Signal evolution loop
	if result.Action != "NOOP" {
		select {
		case e.saveCh <- struct{}{}:
		default:
			// Channel full, evolution will pick it up later
		}
	}

	// Record in session
	if sessionID != "" {
		_ = e.Store.SaveMessage(sessionID, "system",
			fmt.Sprintf("[save] %s: %s (key=%s, tags=%s)", result.Action, result.Message, key, tags))
		_ = e.Store.TouchSession(sessionID)
	}

	slog.Info("save", "action", result.Action, "key", key)

	if result.Action != "NOOP" && e.OnSave != nil {
		e.OnSave(key, content, tags, importance)
	}

	return result, nil
}

// SaveSimple persists a finding, returning only an error.
func (e *Engine) SaveSimple(key, content, tags string, importance int, sessionID, domain string) error {
	_, err := e.Save(key, content, tags, importance, domain)
	return err
}

// TriggerEvolve signals the evolution loop from an external caller.
func (e *Engine) TriggerEvolve() {
	select {
	case e.saveCh <- struct{}{}:
	default:
	}
}

// Delete removes a finding by key and logs the operation.
func (e *Engine) Delete(key string) (*SaveResult, error) {
	sessionID := ""
	sess, err := e.Sessions.Current()
	if err == nil {
		sessionID = sess.ID
	}

	result, err := e.MemMgr.DeleteExplicit(key)
	if err != nil {
		return nil, err
	}

	// Trigger evolution loop if something was actually deleted
	if result.Action == "DELETE" {
		select {
		case e.saveCh <- struct{}{}:
		default:
			// Channel full
		}
	}

	if sessionID != "" {
		_ = e.Store.SaveMessage(sessionID, "system",
			fmt.Sprintf("[delete] %s: %s (key=%s)", result.Action, result.Message, key))
		_ = e.Store.TouchSession(sessionID)
	}

	slog.Info("delete", "action", result.Action, "key", key)
	return result, nil
}

// SaveCh returns the channel that signals save events (for evolution loop).
func (e *Engine) SaveCh() <-chan struct{} {
	return e.saveCh
}
