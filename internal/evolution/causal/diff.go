package causal

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

// EvolutionSnapshot captures the state at a point in time for diff comparison.
type EvolutionSnapshot struct {
	ID            string    `json:"id"`
	EvolutionID   int64     `json:"evolution_id"`
	CausalCount   int       `json:"causal_count"`
	AntiCount     int       `json:"anti_count"`
	TopTopics     string    `json:"top_topics"`    // JSON array of top 10 WeightedTopics
	Confidence    string    `json:"confidence"`    // JSON array of DomainConfidence
	IdentityHash  string    `json:"identity_hash"` // simple hash of the generated identity section
	CreatedAt     time.Time `json:"created_at"`
}

// EvolutionDiff shows what changed between two snapshots.
type EvolutionDiff struct {
	PrevSnapshot  *EvolutionSnapshot `json:"prev"`
	CurrSnapshot  *EvolutionSnapshot `json:"curr"`
	CausalDelta   int                `json:"causal_delta"`
	AntiDelta     int                `json:"anti_delta"`
	NewTopics     []string           `json:"new_topics"`
	RemovedTopics []string           `json:"removed_topics"`
	ConfChanges   []ConfidenceChange `json:"confidence_changes"`
}

// ConfidenceChange shows a domain whose confidence changed.
type ConfidenceChange struct {
	Domain    string  `json:"domain"`
	PrevScore float64 `json:"prev_score"`
	CurrScore float64 `json:"curr_score"`
	Delta     float64 `json:"delta"`
}

// DiffStore manages evolution snapshots for diff comparison.
type DiffStore struct {
	db *sql.DB
}

// NewDiffStore creates a diff store and runs migrations.
func NewDiffStore(db *sql.DB) *DiffStore {
	ds := &DiffStore{db: db}
	ds.migrate()
	return ds
}

func (ds *DiffStore) migrate() {
	ds.db.Exec(`CREATE TABLE IF NOT EXISTS evolution_snapshots (
		id TEXT PRIMARY KEY,
		evolution_id INTEGER DEFAULT 0,
		causal_count INTEGER DEFAULT 0,
		anti_count INTEGER DEFAULT 0,
		top_topics TEXT DEFAULT '[]',
		confidence TEXT DEFAULT '[]',
		identity_hash TEXT DEFAULT '',
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP
	)`)
	ds.db.Exec(`CREATE INDEX IF NOT EXISTS idx_es_time ON evolution_snapshots(created_at)`)
}

// TakeSnapshot records the current state for future diffing.
func (ds *DiffStore) TakeSnapshot(causalStore *Store, topics []WeightedTopic, scores []DomainConfidence, identitySection string) (*EvolutionSnapshot, error) {
	causalCount, _ := causalStore.Count()
	antiCount, _ := causalStore.CountByType(PatternAnti)

	topicsJSON, _ := json.Marshal(topics)
	confJSON, _ := json.Marshal(scores)

	snap := &EvolutionSnapshot{
		ID:           uuid.New().String(),
		CausalCount:  causalCount,
		AntiCount:    antiCount,
		TopTopics:    string(topicsJSON),
		Confidence:   string(confJSON),
		IdentityHash: simpleHash(identitySection),
		CreatedAt:    time.Now().UTC(),
	}

	_, err := ds.db.Exec(`
		INSERT INTO evolution_snapshots (id, causal_count, anti_count, top_topics, confidence, identity_hash, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		snap.ID, snap.CausalCount, snap.AntiCount, snap.TopTopics, snap.Confidence, snap.IdentityHash, snap.CreatedAt)

	return snap, err
}

// LatestDiff computes a diff between the two most recent snapshots.
func (ds *DiffStore) LatestDiff() (*EvolutionDiff, error) {
	rows, err := ds.db.Query(`
		SELECT id, evolution_id, causal_count, anti_count, top_topics, confidence, identity_hash, created_at
		FROM evolution_snapshots ORDER BY created_at DESC LIMIT 2`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var snaps []EvolutionSnapshot
	for rows.Next() {
		var s EvolutionSnapshot
		if err := rows.Scan(&s.ID, &s.EvolutionID, &s.CausalCount, &s.AntiCount, &s.TopTopics, &s.Confidence, &s.IdentityHash, &s.CreatedAt); err != nil {
			return nil, err
		}
		snaps = append(snaps, s)
	}

	if len(snaps) < 2 {
		return nil, fmt.Errorf("need at least 2 snapshots for diff, have %d", len(snaps))
	}

	curr := snaps[0]
	prev := snaps[1]

	return computeDiff(&prev, &curr), nil
}

// ListSnapshots returns recent snapshots.
func (ds *DiffStore) ListSnapshots(limit int) ([]EvolutionSnapshot, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := ds.db.Query(`
		SELECT id, evolution_id, causal_count, anti_count, top_topics, confidence, identity_hash, created_at
		FROM evolution_snapshots ORDER BY created_at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var snaps []EvolutionSnapshot
	for rows.Next() {
		var s EvolutionSnapshot
		if err := rows.Scan(&s.ID, &s.EvolutionID, &s.CausalCount, &s.AntiCount, &s.TopTopics, &s.Confidence, &s.IdentityHash, &s.CreatedAt); err != nil {
			return nil, err
		}
		snaps = append(snaps, s)
	}
	return snaps, nil
}

func computeDiff(prev, curr *EvolutionSnapshot) *EvolutionDiff {
	diff := &EvolutionDiff{
		PrevSnapshot: prev,
		CurrSnapshot: curr,
		CausalDelta:  curr.CausalCount - prev.CausalCount,
		AntiDelta:    curr.AntiCount - prev.AntiCount,
	}

	// Topic diff
	prevTopics := parseTopicNames(prev.TopTopics)
	currTopics := parseTopicNames(curr.TopTopics)

	prevSet := toSet(prevTopics)
	currSet := toSet(currTopics)

	for _, t := range currTopics {
		if !prevSet[t] {
			diff.NewTopics = append(diff.NewTopics, t)
		}
	}
	for _, t := range prevTopics {
		if !currSet[t] {
			diff.RemovedTopics = append(diff.RemovedTopics, t)
		}
	}

	// Confidence diff
	prevConf := parseConfidenceMap(prev.Confidence)
	currConf := parseConfidenceMap(curr.Confidence)

	allDomains := make(map[string]bool)
	for d := range prevConf {
		allDomains[d] = true
	}
	for d := range currConf {
		allDomains[d] = true
	}

	for d := range allDomains {
		pv := prevConf[d]
		cv := currConf[d]
		if pv != cv {
			diff.ConfChanges = append(diff.ConfChanges, ConfidenceChange{
				Domain:    d,
				PrevScore: pv,
				CurrScore: cv,
				Delta:     cv - pv,
			})
		}
	}

	return diff
}

// FormatDiff produces a human-readable diff summary.
func FormatDiff(diff *EvolutionDiff) string {
	if diff == nil {
		return "(no diff available)"
	}

	var sb strings.Builder
	sb.WriteString("## Evolution Diff\n\n")
	sb.WriteString(fmt.Sprintf("**Period:** %s → %s\n\n",
		diff.PrevSnapshot.CreatedAt.Format("2006-01-02 15:04"),
		diff.CurrSnapshot.CreatedAt.Format("2006-01-02 15:04")))

	sb.WriteString(fmt.Sprintf("- Causal patterns: %d → %d (%+d)\n",
		diff.PrevSnapshot.CausalCount, diff.CurrSnapshot.CausalCount, diff.CausalDelta))
	sb.WriteString(fmt.Sprintf("- Anti-patterns: %d → %d (%+d)\n",
		diff.PrevSnapshot.AntiCount, diff.CurrSnapshot.AntiCount, diff.AntiDelta))

	if len(diff.NewTopics) > 0 {
		sb.WriteString(fmt.Sprintf("- **New topics:** %s\n", strings.Join(diff.NewTopics, ", ")))
	}
	if len(diff.RemovedTopics) > 0 {
		sb.WriteString(fmt.Sprintf("- **Faded topics:** %s\n", strings.Join(diff.RemovedTopics, ", ")))
	}

	if len(diff.ConfChanges) > 0 {
		sb.WriteString("\n**Confidence Changes:**\n")
		for _, c := range diff.ConfChanges {
			direction := "+"
			if c.Delta < 0 {
				direction = ""
			}
			sb.WriteString(fmt.Sprintf("  - %s: %.0f%% → %.0f%% (%s%.0f%%)\n",
				c.Domain, c.PrevScore*100, c.CurrScore*100, direction, c.Delta*100))
		}
	}

	return sb.String()
}

// --- helpers ---

func parseTopicNames(jsonStr string) []string {
	var topics []WeightedTopic
	json.Unmarshal([]byte(jsonStr), &topics)
	var names []string
	for _, t := range topics {
		names = append(names, t.Term)
	}
	return names
}

func parseConfidenceMap(jsonStr string) map[string]float64 {
	var scores []DomainConfidence
	json.Unmarshal([]byte(jsonStr), &scores)
	m := make(map[string]float64)
	for _, s := range scores {
		m[s.Domain] = s.CompositeScore
	}
	return m
}

func toSet(items []string) map[string]bool {
	m := make(map[string]bool)
	for _, item := range items {
		m[item] = true
	}
	return m
}

func simpleHash(s string) string {
	// FNV-inspired simple hash for identity comparison
	h := uint64(14695981039346656037)
	for _, c := range s {
		h ^= uint64(c)
		h *= 1099511628211
	}
	return fmt.Sprintf("%016x", h)
}
