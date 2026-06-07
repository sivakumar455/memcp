package evolution

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/sivakumar455/memcp/internal/common"
	"github.com/sivakumar455/memcp/internal/config"
	"github.com/sivakumar455/memcp/internal/evolution/causal"
	"github.com/sivakumar455/memcp/internal/memory"
	"github.com/sivakumar455/memcp/internal/persona"
	"github.com/sivakumar455/memcp/internal/skills"
)

// stopWords is aliased from the shared common package.
var stopWords = common.StopWords

// Engine runs the background evolution loop.
type Engine struct {
	store        *memory.Store
	persona      *persona.Loader
	compactor    *Compactor
	skillEvolver *skills.Evolver
	cfg          config.EvolutionConfig

	CausalStore  *causal.Store
	CausalExt    *causal.Extractor
	Confidence   *causal.ConfidenceEngine
	DiffStore    *causal.DiffStore
	
	saveCh    <-chan struct{}
	
	mu        sync.Mutex // Prevents concurrent evolutions
	
	wg        sync.WaitGroup
	ctx       context.Context
	cancel    context.CancelFunc
}

// NewEngine creates a new Evolution Engine.
func NewEngine(cfg config.EvolutionConfig, store *memory.Store, persona *persona.Loader, saveCh <-chan struct{}, skillEvolver *skills.Evolver) *Engine {
	ctx, cancel := context.WithCancel(context.Background())

	cs := causal.NewStore(store.DB())
	ext := causal.NewExtractor(cs, store)
	conf := causal.NewConfidenceEngine(cs, store)
	ds := causal.NewDiffStore(store.DB())

	return &Engine{
		store:        store,
		persona:      persona,
		compactor:    NewCompactor(store, persona),
		skillEvolver: skillEvolver,
		cfg:          cfg,
		CausalStore:  cs,
		CausalExt:    ext,
		Confidence:   conf,
		DiffStore:    ds,
		saveCh:       saveCh,
		ctx:          ctx,
		cancel:       cancel,
	}
}

// Start runs the background loop.
func (e *Engine) Start() {
	if !e.cfg.Enabled {
		slog.Info("evolution engine disabled in config")
		return
	}

	e.wg.Add(1)
	go e.loop()
}

// Stop signals the loop to shut down and waits for it.
func (e *Engine) Stop() {
	e.cancel()
	e.wg.Wait()
}

// RunCompaction runs full compaction on MEMORY.md without a full evolution cycle.
func (e *Engine) RunCompaction() error {
	return e.compactor.RunFullCompaction()
}

func (e *Engine) loop() {
	defer e.wg.Done()
	slog.Info("evolution engine started")

	// Initial evolution on startup to ensure consistency
	_ = e.Run()

	for {
		select {
		case <-e.ctx.Done():
			return
		case <-e.saveCh:
			// Debounce rapid saves
			time.Sleep(500 * time.Millisecond)
			
			// Drain any additional signals that piled up during sleep
drainLoop:
			for {
				select {
				case <-e.saveCh:
				default:
					break drainLoop
				}
			}

			// Check if we should shut down before running
			select {
			case <-e.ctx.Done():
				return
			default:
			}

			if err := e.Run(); err != nil {
				slog.Error("evolution pipeline failure", "error", err)
			}
		}
	}
}

// Run executes a single evolution cycle.
func (e *Engine) Run() error {
	return e.runWithThreshold(true)
}

// ForceRun executes an evolution cycle unconditionally, bypassing thresholds.
func (e *Engine) ForceRun() error {
	return e.runWithThreshold(false)
}

func (e *Engine) runWithThreshold(checkThresholds bool) error {
	// Prevent concurrent executions
	if !e.mu.TryLock() {
		return nil // Skipped, already running
	}
	defer e.mu.Unlock()

	// Threshold gating: skip evolution if not enough new data has accumulated
	if checkThresholds && e.cfg.MinFindings > 0 {
		lastEvo, _ := e.store.GetLastEvolutionTime()
		newFindings, err := e.store.GetFindingsSince(lastEvo)
		if err == nil && len(newFindings) < e.cfg.MinFindings {
			slog.Debug("evolution skipped: insufficient new findings",
				"new", len(newFindings), "threshold", e.cfg.MinFindings)
			return nil
		}
	}

	slog.Info("running evolution cycle")

	var changes []string

	// 0. Database Maintenance (Decay & Prune)
	if decayed, err := e.store.DecayFindings(60); err == nil && decayed > 0 {
		changes = append(changes, fmt.Sprintf("decayed %d findings", decayed))
	} else if err != nil {
		slog.Error("decay error", "error", err)
	}
	if pruned, err := e.store.PruneTransientFindings(14); err == nil && pruned > 0 {
		changes = append(changes, fmt.Sprintf("pruned %d findings", pruned))
	} else if err != nil {
		slog.Error("prune error", "error", err)
	}

	// Count findings after prune for audit trail
	findingsCount, _ := e.store.CountFindings()

	// 1. Run full compaction on MEMORY.md
	if err := e.compactor.RunFullCompaction(); err != nil {
		slog.Error("compaction error", "error", err)
	} else {
		changes = append(changes, "compacted MEMORY.md")
	}

	// 2. Extract causal patterns from findings
	if e.CausalExt != nil {
		if extracted, err := e.CausalExt.ExtractAll(); err != nil {
			slog.Error("causal extraction error", "error", err)
		} else if extracted > 0 {
			changes = append(changes, fmt.Sprintf("extracted %d causal patterns", extracted))
		}
	}

	// 2.5. Update IDENTITY.md patterns (includes feedback signals + causal knowledge)
	if err := e.updateIdentityPatterns(); err != nil {
		return fmt.Errorf("updating IDENTITY.md patterns: %w", err)
	}
	changes = append(changes, "updated IDENTITY.md patterns")

	// 3. Run per-skill evolution
	if e.skillEvolver != nil {
		if err := e.skillEvolver.EvolveAll(); err != nil {
			slog.Error("skill evolution error", "error", err)
		} else {
			changes = append(changes, "evolved skills")
		}
	}

	// 4. DB Maintenance
	if err := e.store.MaintainDB(); err != nil {
		slog.Error("db maintenance error", "error", err)
	}

	// Record in audit trail with actual data
	e.recordEvolution(findingsCount, strings.Join(changes, "; "))

	// Take evolution snapshot for diff view
	if e.DiffStore != nil && e.CausalStore != nil {
		findings, _ := e.store.ListFindings(1000, 0)
		topics := causal.ExtractWeightedTopics(findings, 15, 30)
		scores, _ := e.Confidence.CalculateDomainConfidence()
		e.DiffStore.TakeSnapshot(e.CausalStore, topics, scores, strings.Join(changes, "; "))
	}

	return nil
}

func (e *Engine) updateIdentityPatterns() error {
	findings, err := e.store.ListFindings(1000, 0)
	if err != nil {
		return err
	}

	tagCounts := make(map[string]int)

	// Core Insights from specific high-importance findings
	var insights []string

	for _, f := range findings {
		// Tags
		if f.Tags != "" {
			for _, tag := range strings.Split(f.Tags, ",") {
				t := strings.ToLower(strings.TrimSpace(tag))
				if t != "" {
					tagCounts[t]++
				}
			}
		}

		// Permanent Findings -> Core Insights
		if f.Importance == 2 {
			firstLine := strings.Split(f.Content, "\n")[0]
			summary := firstLine
			if len(summary) > 200 {
				summary = summary[:197] + "..."
			}
			insights = append(insights, fmt.Sprintf("- **%s**: %s", f.Key, summary))
		}
	}

	var sb strings.Builder
	sb.WriteString("\n## Learned Patterns\n\n*Auto-generated from accumulated findings. Updated by soul evolution.*\n\n")

	// Recurring topics (Tags count >= 2)
	topics := sortMap(tagCounts, 2)
	maxPatterns := e.cfg.MaxIdentityPatterns
	if maxPatterns <= 0 {
		maxPatterns = 30
	}

	if len(topics) > 0 {
		sb.WriteString("### Recurring Topics\n")
		for i, topic := range topics {
			if i >= maxPatterns/2 {
				break
			}
			sb.WriteString(fmt.Sprintf("- **%s** (seen %d times)\n", topic.Key, topic.Val))
		}
		sb.WriteString("\n")
	}

	// Feedback Signals (approval/rejection patterns)
	var approvalInsights []string
	var rejectionInsights []string
	for _, f := range findings {
		if !strings.Contains(f.Tags, "feedback") {
			continue
		}
		firstLine := strings.Split(f.Content, "\n")[0]
		if len(firstLine) > 200 {
			firstLine = firstLine[:197] + "..."
		}
		if strings.Contains(f.Tags, "positive") {
			approvalInsights = append(approvalInsights, fmt.Sprintf("- %s", firstLine))
		} else if strings.Contains(f.Tags, "negative") {
			rejectionInsights = append(rejectionInsights, fmt.Sprintf("- %s", firstLine))
		}
	}

	if len(rejectionInsights) > 0 {
		sb.WriteString("### Learned from Rejections (Avoid These Patterns)\n")
		for i, r := range rejectionInsights {
			if i >= 10 {
				break
			}
			sb.WriteString(r + "\n")
		}
		sb.WriteString("\n")
	}

	if len(approvalInsights) > 0 {
		sb.WriteString("### Confirmed Good Patterns (From Approvals)\n")
		for i, a := range approvalInsights {
			if i >= 10 {
				break
			}
			sb.WriteString(a + "\n")
		}
		sb.WriteString("\n")
	}

	// Extracted Core Insights
	if len(insights) > 0 {
		sb.WriteString("### Core Insights (Permanent Knowledge)\n")
		for i, insight := range insights {
			if i >= maxPatterns {
				break
			}
			sb.WriteString(insight + "\n")
		}
		sb.WriteString("\n")
	}

	// Causal Knowledge section (if-then, resolution patterns)
	if e.CausalStore != nil {
		causalPatterns, _ := e.CausalStore.ListAll(30)
		causalSection := causal.FormatForIdentity(causalPatterns)
		if causalSection != "" {
			sb.WriteString(causalSection)
		}

		// Anti-patterns as warnings
		antiPatterns, _ := e.CausalStore.ListByType(causal.PatternAnti, 10)
		if len(antiPatterns) > 0 {
			sb.WriteString("### Known Anti-Patterns (Avoid)\n")
			for i, ap := range antiPatterns {
				if i >= 10 {
					break
				}
				sb.WriteString(fmt.Sprintf("- %s → %s\n", ap.Condition, ap.Outcome))
			}
			sb.WriteString("\n")
		}
	}

	// TF-IDF weighted topics (replacing simple tag counting for deep evolution)
	weightedTopics := causal.ExtractWeightedTopics(findings, 15, 30)
	if len(weightedTopics) > 0 {
		sb.WriteString(causal.FormatWeightedTopicsForIdentity(weightedTopics))
	}

	// Cross-domain patterns
	crossDomain := causal.CrossDomainPatterns(findings, 2)
	if len(crossDomain) > 0 {
		sb.WriteString(causal.FormatCrossDomainForIdentity(crossDomain))
	}

	// Confidence scores
	if e.Confidence != nil {
		scores, _ := e.Confidence.CalculateDomainConfidence()
		if len(scores) > 0 {
			sb.WriteString("### Domain Confidence\n")
			for _, s := range scores {
				sb.WriteString(fmt.Sprintf("- **%s**: %.0f%% confidence → %s (%d findings)\n",
					s.Domain, s.CompositeScore*100, s.RecommendedAction, s.FindingsCount))
			}
			sb.WriteString("\n")
		}
	}

	if len(topics) == 0 && len(insights) == 0 && len(approvalInsights) == 0 && len(rejectionInsights) == 0 {
		sb.WriteString("(No recurring patterns or core insights learned yet.)\n")
	}

	// Write the evolved content to IDENTITY.evolved.md (separate from authored IDENTITY.md).
	return e.persona.UpdateFile(persona.FileIdentityEvolved, sb.String())
}

func (e *Engine) recordEvolution(findingsCount int, contentSummary string) {
	if err := e.store.SaveEvolution("auto", "all", contentSummary,
		fmt.Sprintf("Processed %d findings", findingsCount),
		findingsCount, 0); err != nil {
		slog.Error("failed to record evolution", "error", err)
	}
}

type kv struct {
	Key string
	Val int
}

func sortMap(m map[string]int, threshold int) []kv {
	var kvs []kv
	for k, v := range m {
		if v >= threshold {
			kvs = append(kvs, kv{k, v})
		}
	}
	sort.Slice(kvs, func(i, j int) bool {
		if kvs[i].Val == kvs[j].Val {
			return kvs[i].Key < kvs[j].Key
		}
		return kvs[i].Val > kvs[j].Val
	})
	return kvs
}
