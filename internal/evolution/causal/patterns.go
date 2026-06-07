// Package causal implements deep causal reasoning over accumulated findings,
// extracting if-then rules, resolution patterns, anti-patterns, and confidence scores.
package causal

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/sivakumar455/memcp/internal/memory"
)

// PatternType categorizes causal patterns.
type PatternType string

const (
	PatternIfThen      PatternType = "if_then"
	PatternResolution  PatternType = "resolution"
	PatternAnti        PatternType = "anti_pattern"
	PatternCorrelation PatternType = "correlation"
)

// CausalPattern is a structured if-then rule extracted from findings.
type CausalPattern struct {
	ID          string      `json:"id"`
	Type        PatternType `json:"type"`
	Condition   string      `json:"condition"` // "When X happens in environment Y"
	Outcome     string      `json:"outcome"`   // "the root cause is Z"
	Domain      string      `json:"domain"`
	Tags        string      `json:"tags"`
	Occurrences int         `json:"occurrences"` // N out of M times
	TotalSeen   int         `json:"total_seen"`
	Confidence  float64     `json:"confidence"`  // occurrences / total_seen
	SourceKeys  string      `json:"source_keys"` // comma-separated finding keys that support this
	CreatedAt   time.Time   `json:"created_at"`
	UpdatedAt   time.Time   `json:"updated_at"`
}

// ConfidenceLabel returns a human-readable confidence label.
func (p CausalPattern) ConfidenceLabel() string {
	switch {
	case p.Confidence >= 0.8:
		return "high"
	case p.Confidence >= 0.5:
		return "medium"
	default:
		return "low"
	}
}

// Store manages causal pattern persistence.
type Store struct {
	db *sql.DB
}

// NewStore creates a causal pattern store and runs migrations.
func NewStore(db *sql.DB) *Store {
	s := &Store{db: db}
	s.migrate()
	return s
}

func (s *Store) migrate() {
	ddl := []string{
		`CREATE TABLE IF NOT EXISTS causal_patterns (
			id TEXT PRIMARY KEY,
			type TEXT NOT NULL,
			condition_text TEXT NOT NULL,
			outcome_text TEXT NOT NULL,
			domain TEXT DEFAULT '',
			tags TEXT DEFAULT '',
			occurrences INTEGER DEFAULT 1,
			total_seen INTEGER DEFAULT 1,
			confidence REAL DEFAULT 1.0,
			source_keys TEXT DEFAULT '',
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_cp_type ON causal_patterns(type)`,
		`CREATE INDEX IF NOT EXISTS idx_cp_domain ON causal_patterns(domain)`,
		`CREATE INDEX IF NOT EXISTS idx_cp_confidence ON causal_patterns(confidence)`,
	}
	for _, q := range ddl {
		s.db.Exec(q)
	}
}

func (s *Store) Upsert(p CausalPattern) error {
	if p.ID == "" {
		p.ID = uuid.New().String()
	}
	now := time.Now().UTC()

	// Check for existing pattern with same condition+outcome
	var existingID string
	err := s.db.QueryRow(`
		SELECT id FROM causal_patterns WHERE condition_text = ? AND outcome_text = ? AND type = ?`,
		p.Condition, p.Outcome, p.Type).Scan(&existingID)

	if err == nil {
		// Update existing
		_, err = s.db.Exec(`
			UPDATE causal_patterns SET occurrences = occurrences + 1,
			       total_seen = total_seen + 1,
			       confidence = CAST((occurrences + 1) AS REAL) / CAST((total_seen + 1) AS REAL),
			       source_keys = CASE WHEN source_keys = '' THEN ? ELSE source_keys || ',' || ? END,
			       updated_at = ?
			WHERE id = ?`, p.SourceKeys, p.SourceKeys, now, existingID)
		return err
	}

	// Insert new
	p.Confidence = float64(p.Occurrences) / float64(max(p.TotalSeen, 1))
	_, err = s.db.Exec(`
		INSERT INTO causal_patterns (id, type, condition_text, outcome_text, domain, tags, occurrences, total_seen, confidence, source_keys, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, p.ID, p.Type, p.Condition, p.Outcome, p.Domain, p.Tags, p.Occurrences, p.TotalSeen, p.Confidence, p.SourceKeys, now, now)
	return err
}

func (s *Store) ListByType(pType PatternType, limit int) ([]CausalPattern, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.Query(`
		SELECT id, type, condition_text, outcome_text, domain, tags, occurrences, total_seen, confidence, source_keys, created_at, updated_at
		FROM causal_patterns WHERE type = ? ORDER BY confidence DESC, occurrences DESC LIMIT ?`, pType, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanPatterns(rows)
}

func (s *Store) ListByDomain(domain string, limit int) ([]CausalPattern, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.Query(`
		SELECT id, type, condition_text, outcome_text, domain, tags, occurrences, total_seen, confidence, source_keys, created_at, updated_at
		FROM causal_patterns WHERE domain = ? ORDER BY confidence DESC, occurrences DESC LIMIT ?`, domain, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanPatterns(rows)
}

func (s *Store) ListAll(limit int) ([]CausalPattern, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.db.Query(`
		SELECT id, type, condition_text, outcome_text, domain, tags, occurrences, total_seen, confidence, source_keys, created_at, updated_at
		FROM causal_patterns ORDER BY confidence DESC, occurrences DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanPatterns(rows)
}

func (s *Store) MatchForRecall(query string, limit int) ([]CausalPattern, error) {
	if limit <= 0 {
		limit = 5
	}
	// Search condition and outcome text for query keywords
	keywords := extractKeywords(query)
	if len(keywords) == 0 {
		return nil, nil
	}

	// Build OR conditions for keyword matching
	var conditions []string
	var args []any
	for _, kw := range keywords {
		conditions = append(conditions, "(condition_text LIKE ? OR outcome_text LIKE ? OR tags LIKE ?)")
		like := "%" + kw + "%"
		args = append(args, like, like, like)
	}

	q := fmt.Sprintf(`
		SELECT id, type, condition_text, outcome_text, domain, tags, occurrences, total_seen, confidence, source_keys, created_at, updated_at
		FROM causal_patterns WHERE (%s) ORDER BY confidence DESC, occurrences DESC LIMIT ?`,
		strings.Join(conditions, " OR "))
	args = append(args, limit)

	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanPatterns(rows)
}

func (s *Store) Count() (int, error) {
	var c int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM causal_patterns`).Scan(&c)
	return c, err
}

func (s *Store) CountByType(pType PatternType) (int, error) {
	var c int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM causal_patterns WHERE type = ?`, pType).Scan(&c)
	return c, err
}

func (s *Store) Delete(id string) error {
	_, err := s.db.Exec(`DELETE FROM causal_patterns WHERE id = ?`, id)
	return err
}

// --- Extractor: builds causal patterns from findings ---

// Extractor analyzes findings and extracts causal patterns.
type Extractor struct {
	store    *Store
	memStore *memory.Store
}

// NewExtractor creates a new causal pattern extractor.
func NewExtractor(causalStore *Store, memStore *memory.Store) *Extractor {
	return &Extractor{store: causalStore, memStore: memStore}
}

// ExtractAll runs all extraction passes over findings.
func (ex *Extractor) ExtractAll() (int, error) {
	findings, err := ex.memStore.ListFindings(1000, 0)
	if err != nil {
		return 0, fmt.Errorf("loading findings: %w", err)
	}

	total := 0
	total += ex.extractIfThenPatterns(findings)
	total += ex.extractResolutionPatterns(findings)
	total += ex.extractCorrelations(findings)
	total += ex.extractAntiPatterns(findings)
	return total, nil
}

// extractIfThenPatterns finds "when X -> root cause Y" from findings tagged with root-cause.
func (ex *Extractor) extractIfThenPatterns(findings []*memory.Finding) int {
	count := 0
	for _, f := range findings {
		if !containsTag(f.Tags, "root-cause") && !containsTag(f.Tags, "defect") {
			continue
		}

		condition, outcome := parseIfThen(f.Content)
		if condition == "" || outcome == "" {
			continue
		}

		p := CausalPattern{
			Type:        PatternIfThen,
			Condition:   condition,
			Outcome:     outcome,
			Domain:      f.Domain,
			Tags:        f.Tags,
			Occurrences: 1,
			TotalSeen:   1,
			SourceKeys:  f.Key,
		}
		if err := ex.store.Upsert(p); err == nil {
			count++
		}
	}
	return count
}

// extractResolutionPatterns finds "issue X resolved by action Y" from finding sequences.
func (ex *Extractor) extractResolutionPatterns(findings []*memory.Finding) int {
	count := 0

	// Group findings by key prefix (e.g., "A-12345" and "A-12345-fix")
	groups := make(map[string][]*memory.Finding)
	for _, f := range findings {
		prefix := extractPrefix(f.Key)
		if prefix != "" {
			groups[prefix] = append(groups[prefix], f)
		}
	}

	for prefix, group := range groups {
		if len(group) < 2 {
			continue
		}

		// Sort by creation time
		sort.Slice(group, func(i, j int) bool {
			return group[i].CreatedAt.Before(group[j].CreatedAt)
		})

		// Look for problem -> resolution sequence
		var problem, resolution *memory.Finding
		for _, f := range group {
			if containsTag(f.Tags, "root-cause") || containsTag(f.Tags, "defect") {
				problem = f
			}
			if containsTag(f.Tags, "workaround") || containsTag(f.Tags, "fix") || containsTag(f.Tags, "resolution") {
				resolution = f
			}
		}

		if problem != nil && resolution != nil {
			p := CausalPattern{
				Type:        PatternResolution,
				Condition:   truncStr(problem.Content, 300),
				Outcome:     truncStr(resolution.Content, 300),
				Domain:      problem.Domain,
				Tags:        combTags(problem.Tags, resolution.Tags),
				Occurrences: 1,
				TotalSeen:   1,
				SourceKeys:  prefix,
			}
			if err := ex.store.Upsert(p); err == nil {
				count++
			}
		}
	}
	return count
}

// extractCorrelations finds findings that co-occur within a time window.
func (ex *Extractor) extractCorrelations(findings []*memory.Finding) int {
	count := 0
	window := 30 * time.Minute

	// Sort by time
	sorted := make([]*memory.Finding, len(findings))
	copy(sorted, findings)
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].CreatedAt.Before(sorted[j].CreatedAt)
	})

	seen := make(map[string]bool)
	for i := 0; i < len(sorted); i++ {
		for j := i + 1; j < len(sorted); j++ {
			if sorted[j].CreatedAt.Sub(sorted[i].CreatedAt) > window {
				break
			}
			// Same domain, different keys — likely related
			if sorted[i].Domain == sorted[j].Domain && sorted[i].Key != sorted[j].Key {
				pairKey := sorted[i].Key + "↔" + sorted[j].Key
				if seen[pairKey] {
					continue
				}
				seen[pairKey] = true

				p := CausalPattern{
					Type:        PatternCorrelation,
					Condition:   fmt.Sprintf("%s (at %s)", truncStr(sorted[i].Content, 150), sorted[i].CreatedAt.Format("15:04")),
					Outcome:     fmt.Sprintf("%s (at %s)", truncStr(sorted[j].Content, 150), sorted[j].CreatedAt.Format("15:04")),
					Domain:      sorted[i].Domain,
					Tags:        combTags(sorted[i].Tags, sorted[j].Tags),
					Occurrences: 1,
					TotalSeen:   1,
					SourceKeys:  sorted[i].Key + "," + sorted[j].Key,
				}
				if err := ex.store.Upsert(p); err == nil {
					count++
				}
			}
		}
	}
	return count
}

// extractAntiPatterns extracts "things that don't work" from rejection feedback.
func (ex *Extractor) extractAntiPatterns(findings []*memory.Finding) int {
	count := 0
	for _, f := range findings {
		if !containsTag(f.Tags, "feedback") || !containsTag(f.Tags, "negative") {
			continue
		}

		p := CausalPattern{
			Type:        PatternAnti,
			Condition:   fmt.Sprintf("Agent attempted: %s", truncStr(f.Key, 200)),
			Outcome:     fmt.Sprintf("Rejected: %s", truncStr(f.Content, 300)),
			Domain:      f.Domain,
			Tags:        f.Tags,
			Occurrences: 1,
			TotalSeen:   1,
			SourceKeys:  f.Key,
		}
		if err := ex.store.Upsert(p); err == nil {
			count++
		}
	}

	// Also extract from workflow execution failures
	// (Workflow store is accessed via the shared DB)
	rows, err := ex.store.db.Query(`
		SELECT w.name, e.notes, e.context_env
		FROM workflow_executions e
		JOIN workflows w ON e.workflow_id = w.id
		WHERE e.outcome = 'failure' AND e.notes != ''
		ORDER BY e.started_at DESC LIMIT 50`)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var name, notes, env string
			if rows.Scan(&name, &notes, &env) == nil {
				p := CausalPattern{
					Type:        PatternAnti,
					Condition:   fmt.Sprintf("Workflow '%s' failed (env: %s)", name, env),
					Outcome:     truncStr(notes, 300),
					Domain:      "workflow",
					Tags:        "anti-pattern,workflow",
					Occurrences: 1,
					TotalSeen:   1,
					SourceKeys:  "workflow:" + name,
				}
				ex.store.Upsert(p)
				count++
			}
		}
	}

	return count
}

// FormatForIdentity produces a markdown section for IDENTITY.md inclusion.
func FormatForIdentity(patterns []CausalPattern) string {
	if len(patterns) == 0 {
		return ""
	}

	var sb strings.Builder
	sb.WriteString("### Causal Knowledge\n\n")

	// Group by type
	byType := make(map[PatternType][]CausalPattern)
	for _, p := range patterns {
		byType[p.Type] = append(byType[p.Type], p)
	}

	if ifs, ok := byType[PatternIfThen]; ok && len(ifs) > 0 {
		sb.WriteString("**If-Then Rules:**\n")
		for i, p := range ifs {
			if i >= 10 {
				break
			}
			sb.WriteString(fmt.Sprintf("- When: %s → Then: %s (%.0f%% confidence, %d occurrences)\n",
				truncStr(p.Condition, 100), truncStr(p.Outcome, 100), p.Confidence*100, p.Occurrences))
		}
		sb.WriteString("\n")
	}

	if res, ok := byType[PatternResolution]; ok && len(res) > 0 {
		sb.WriteString("**Resolution Patterns:**\n")
		for i, p := range res {
			if i >= 10 {
				break
			}
			sb.WriteString(fmt.Sprintf("- Issue: %s → Fix: %s (%.0f%% confidence)\n",
				truncStr(p.Condition, 100), truncStr(p.Outcome, 100), p.Confidence*100))
		}
		sb.WriteString("\n")
	}

	return sb.String()
}

// FormatAntiPatternsForRecall produces a warning block for recall context.
func FormatAntiPatternsForRecall(patterns []CausalPattern) string {
	if len(patterns) == 0 {
		return ""
	}

	var sb strings.Builder
	sb.WriteString("--- Anti-Pattern Warnings ---\n")
	sb.WriteString("These approaches have failed before. Avoid or verify carefully:\n\n")

	for i, p := range patterns {
		if i >= 5 {
			break
		}
		sb.WriteString(fmt.Sprintf("* **AVOID**: %s\n  Reason: %s\n\n", truncStr(p.Condition, 150), truncStr(p.Outcome, 150)))
	}

	return sb.String()
}

// --- Helpers ---

func scanPatterns(rows *sql.Rows) ([]CausalPattern, error) {
	var result []CausalPattern
	for rows.Next() {
		var p CausalPattern
		if err := rows.Scan(&p.ID, &p.Type, &p.Condition, &p.Outcome, &p.Domain, &p.Tags,
			&p.Occurrences, &p.TotalSeen, &p.Confidence, &p.SourceKeys, &p.CreatedAt, &p.UpdatedAt); err != nil {
			return nil, err
		}
		result = append(result, p)
	}
	return result, nil
}

func parseIfThen(content string) (condition, outcome string) {
	lower := strings.ToLower(content)

	// Try "Root cause: X" patterns
	for _, prefix := range []string{"root cause:", "root-cause:", "cause:", "issue:"} {
		if idx := strings.Index(lower, prefix); idx >= 0 {
			condition = strings.TrimSpace(content[:idx])
			outcome = strings.TrimSpace(content[idx+len(prefix):])
			if nl := strings.Index(outcome, "\n"); nl > 0 {
				outcome = outcome[:nl]
			}
			return truncStr(condition, 300), truncStr(outcome, 300)
		}
	}

	// Try "When X -> Y" or "X because Y" patterns
	for _, sep := range []string{" -> ", " → ", " because ", " due to "} {
		if idx := strings.Index(lower, sep); idx > 0 {
			condition = strings.TrimSpace(content[:idx])
			outcome = strings.TrimSpace(content[idx+len(sep):])
			if nl := strings.Index(outcome, "\n"); nl > 0 {
				outcome = outcome[:nl]
			}
			return truncStr(condition, 300), truncStr(outcome, 300)
		}
	}

	// Fall back: first line is condition, second line is outcome
	lines := strings.SplitN(content, "\n", 3)
	if len(lines) >= 2 {
		return truncStr(strings.TrimSpace(lines[0]), 300), truncStr(strings.TrimSpace(lines[1]), 300)
	}

	return "", ""
}

func extractPrefix(key string) string {
	parts := strings.Split(key, "-")
	if len(parts) >= 2 {
		// Check if it looks like JIRA-style (letters-numbers)
		prefix := parts[0] + "-" + parts[1]
		if len(parts[0]) >= 2 && len(parts[1]) >= 1 {
			return prefix
		}
	}
	return key
}

func containsTag(tags, needle string) bool {
	for _, t := range strings.Split(tags, ",") {
		if strings.TrimSpace(t) == needle {
			return true
		}
	}
	return false
}

func combTags(a, b string) string {
	seen := make(map[string]bool)
	var result []string
	for _, tags := range []string{a, b} {
		for _, t := range strings.Split(tags, ",") {
			t = strings.TrimSpace(t)
			if t != "" && !seen[t] {
				seen[t] = true
				result = append(result, t)
			}
		}
	}
	return strings.Join(result, ",")
}

func truncStr(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n-3] + "..."
}

func extractKeywords(query string) []string {
	stopWords := map[string]bool{
		"the": true, "a": true, "an": true, "is": true, "in": true,
		"on": true, "at": true, "to": true, "for": true, "of": true,
		"and": true, "or": true, "not": true, "with": true, "from": true,
		"what": true, "how": true, "why": true, "when": true, "where": true,
	}
	var keywords []string
	for _, w := range strings.Fields(strings.ToLower(query)) {
		if len(w) > 2 && !stopWords[w] {
			keywords = append(keywords, w)
		}
	}
	return keywords
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// --- Confidence Scoring ---

// DomainConfidence calculates a per-domain confidence score.
type DomainConfidence struct {
	Domain            string  `json:"domain"`
	FindingsCount     int     `json:"findings_count"`
	WorkflowSuccess   float64 `json:"workflow_success_rate"`
	FeedbackRatio     float64 `json:"feedback_ratio"` // approvals / (approvals + rejections)
	EnvFamiliarity    float64 `json:"env_familiarity"`
	CompositeScore    float64 `json:"composite_score"`
	RecommendedAction string  `json:"recommended_action"` // "autonomous", "suggest", "ask_first"
}

// ConfidenceEngine calculates confidence scores across domains.
type ConfidenceEngine struct {
	causalStore *Store
	memStore    *memory.Store
}

// NewConfidenceEngine creates a confidence calculator.
func NewConfidenceEngine(causalStore *Store, memStore *memory.Store) *ConfidenceEngine {
	return &ConfidenceEngine{causalStore: causalStore, memStore: memStore}
}

// CalculateDomainConfidence computes confidence for all known domains.
func (ce *ConfidenceEngine) CalculateDomainConfidence() ([]DomainConfidence, error) {
	findings, err := ce.memStore.ListFindings(1000, 0)
	if err != nil {
		return nil, err
	}

	// Group by domain
	domainFindings := make(map[string]int)
	domainPositive := make(map[string]int)
	domainNegative := make(map[string]int)
	for _, f := range findings {
		d := f.Domain
		if d == "" {
			d = "general"
		}
		domainFindings[d]++
		if containsTag(f.Tags, "feedback") {
			if containsTag(f.Tags, "positive") {
				domainPositive[d]++
			} else if containsTag(f.Tags, "negative") {
				domainNegative[d]++
			}
		}
	}

	// Get workflow success rates by domain (from causal_patterns)
	wfSuccess := make(map[string]float64)
	rows, err := ce.causalStore.db.Query(`
		SELECT domain, AVG(confidence) FROM causal_patterns
		WHERE type IN ('if_then', 'resolution') AND domain != ''
		GROUP BY domain`)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var d string
			var avg float64
			if rows.Scan(&d, &avg) == nil {
				wfSuccess[d] = avg
			}
		}
	}

	// Environment familiarity from profile
	envEntries, _ := ce.memStore.GetProfileByCategory("environment", 50)
	totalEnvHits := 0
	for _, e := range envEntries {
		totalEnvHits += e.HitCount
	}

	var results []DomainConfidence
	for domain, count := range domainFindings {
		pos := domainPositive[domain]
		neg := domainNegative[domain]
		feedbackTotal := pos + neg

		feedbackRatio := 0.5 // neutral default
		if feedbackTotal > 0 {
			feedbackRatio = float64(pos) / float64(feedbackTotal)
		}

		wfRate := wfSuccess[domain]
		if wfRate == 0 {
			wfRate = 0.5 // neutral
		}

		// Findings depth: log scale, max out at ~100 findings
		findingsScore := math.Min(1.0, math.Log1p(float64(count))/math.Log1p(100))

		// Environment familiarity (how often this domain's env is used)
		envScore := 0.5
		if totalEnvHits > 0 {
			envScore = math.Min(1.0, float64(count)/float64(totalEnvHits)*5)
		}

		composite := 0.30*findingsScore + 0.30*feedbackRatio + 0.25*wfRate + 0.15*envScore

		action := "ask_first"
		switch {
		case composite >= 0.90:
			action = "autonomous"
		case composite >= 0.6:
			action = "suggest"
		}

		results = append(results, DomainConfidence{
			Domain:            domain,
			FindingsCount:     count,
			WorkflowSuccess:   wfRate,
			FeedbackRatio:     feedbackRatio,
			EnvFamiliarity:    envScore,
			CompositeScore:    composite,
			RecommendedAction: action,
		})
	}

	sort.Slice(results, func(i, j int) bool {
		return results[i].CompositeScore > results[j].CompositeScore
	})

	return results, nil
}

// FormatConfidenceForRecall produces a text block showing domain confidence.
func FormatConfidenceForRecall(scores []DomainConfidence) string {
	if len(scores) == 0 {
		return ""
	}

	var sb strings.Builder
	sb.WriteString("--- Domain Confidence ---\n")
	for _, s := range scores {
		sb.WriteString(fmt.Sprintf("- %s: %.0f%% confidence (%s) — %d findings, %.0f%% approval rate\n",
			s.Domain, s.CompositeScore*100, s.RecommendedAction, s.FindingsCount, s.FeedbackRatio*100))
	}
	return sb.String()
}

// FormatConfidenceJSON returns confidence data as JSON for the dashboard.
func FormatConfidenceJSON(scores []DomainConfidence) string {
	b, _ := json.MarshalIndent(scores, "", "  ")
	return string(b)
}
