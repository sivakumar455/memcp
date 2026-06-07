package workflow

import (
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"time"
)

// MatchResult represents a workflow that matched a recall query.
type MatchResult struct {
	Workflow      Workflow
	Steps         []Step
	MatchScore    float64 // 0.0 to 1.0
	MatchReason   string
}

// Matcher finds workflows relevant to a recall query.
type Matcher struct {
	store *Store
}

// NewMatcher creates a workflow matcher.
func NewMatcher(store *Store) *Matcher {
	return &Matcher{store: store}
}

// Match finds workflows relevant to the given query, ranked by a composite score.
// Score = triggerMatchStrength * successRate * recency
func (m *Matcher) Match(query string, maxResults int) ([]MatchResult, error) {
	if maxResults <= 0 {
		maxResults = 5
	}

	candidates, err := m.store.MatchTrigger(query)
	if err != nil {
		return nil, err
	}

	// Also check workflows by name/domain/tags keyword overlap
	allWfs, err := m.store.ListWorkflows("", 100)
	if err != nil {
		return nil, err
	}
	candidateIDs := make(map[string]bool)
	for _, c := range candidates {
		candidateIDs[c.ID] = true
	}
	for _, w := range allWfs {
		if !candidateIDs[w.ID] && keywordMatch(query, w) {
			candidates = append(candidates, w)
		}
	}

	var results []MatchResult
	queryLower := strings.ToLower(query)

	for _, wf := range candidates {
		triggerScore := computeTriggerScore(queryLower, wf)
		successScore := computeSuccessScore(wf)
		recencyScore := computeRecencyScore(wf.UpdatedAt)

		composite := triggerScore * successScore * recencyScore
		if composite < 0.05 {
			continue
		}

		steps, _ := m.store.GetSteps(wf.ID)

		reason := fmt.Sprintf("trigger=%.2f success=%.2f recency=%.2f", triggerScore, successScore, recencyScore)

		results = append(results, MatchResult{
			Workflow:    wf,
			Steps:       steps,
			MatchScore:  composite,
			MatchReason: reason,
		})
	}

	sort.Slice(results, func(i, j int) bool {
		return results[i].MatchScore > results[j].MatchScore
	})

	if len(results) > maxResults {
		results = results[:maxResults]
	}

	return results, nil
}

// FormatForRecall produces a text block suitable for insertion into the recall context.
func FormatForRecall(matches []MatchResult) string {
	if len(matches) == 0 {
		return ""
	}

	var sb strings.Builder
	sb.WriteString("--- Matched Workflows ---\n")
	sb.WriteString("These workflows match your current task. Consider replaying them.\n\n")

	for _, m := range matches {
		rate := "never run"
		if r := m.Workflow.SuccessRate(); r >= 0 {
			rate = fmt.Sprintf("%.0f%% success", r)
		}
		sb.WriteString(fmt.Sprintf("* **%s** (score: %.2f, %s, v%d)\n",
			m.Workflow.Name, m.MatchScore, rate, m.Workflow.Version))
		if m.Workflow.Description != "" {
			sb.WriteString(fmt.Sprintf("  %s\n", m.Workflow.Description))
		}
		sb.WriteString(fmt.Sprintf("  Domain: %s | Tags: %s | Last updated: %s\n",
			m.Workflow.Domain, m.Workflow.Tags, m.Workflow.UpdatedAt.Format("2006-01-02")))
		sb.WriteString(fmt.Sprintf("  Steps: %d | Replay with: agent_workflow(operation=\"replay\", name=\"%s\", ...)\n\n",
			len(m.Steps), m.Workflow.Name))
	}

	return sb.String()
}

// --- Scoring functions ---

func computeTriggerScore(queryLower string, wf Workflow) float64 {
	if wf.TriggerPattern == "" {
		return 0.3 // baseline for keyword-only matches
	}

	re, err := regexp.Compile("(?i)" + wf.TriggerPattern)
	if err != nil {
		return 0.1
	}

	if re.MatchString(queryLower) {
		return 1.0
	}
	return 0.1
}

func computeSuccessScore(wf Workflow) float64 {
	total := wf.SuccessCount + wf.FailureCount
	if total == 0 {
		return 0.5 // neutral for untested workflows
	}
	rate := float64(wf.SuccessCount) / float64(total)
	return 0.3 + 0.7*rate // range: 0.3 to 1.0
}

func computeRecencyScore(updatedAt time.Time) float64 {
	daysSince := time.Since(updatedAt).Hours() / 24
	if daysSince <= 1 {
		return 1.0
	}
	// Exponential decay: half-life of 30 days
	return math.Max(0.1, math.Exp(-0.023*daysSince))
}

func keywordMatch(query string, wf Workflow) bool {
	queryWords := strings.Fields(strings.ToLower(query))
	target := strings.ToLower(wf.Name + " " + wf.Domain + " " + wf.Tags + " " + wf.Description)

	matches := 0
	for _, word := range queryWords {
		if len(word) < 3 {
			continue
		}
		if strings.Contains(target, word) {
			matches++
		}
	}
	return matches >= 1
}
