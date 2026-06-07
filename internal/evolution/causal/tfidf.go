package causal

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/sivakumar455/memcp/internal/common"
	"github.com/sivakumar455/memcp/internal/memory"
)

// tfidfStopWords is aliased from the shared common package.
var tfidfStopWords = common.StopWords

// WeightedTopic is a topic extracted with TF-IDF weighting and temporal decay.
type WeightedTopic struct {
	Term       string  `json:"term"`
	TfIdf      float64 `json:"tfidf"`
	Recency    float64 `json:"recency"`    // 0.0 to 1.0
	FinalScore float64 `json:"final_score"`
}

// ExtractWeightedTopics uses TF-IDF with temporal decay to extract meaningful topics from findings.
// This replaces simple tag counting with statistically grounded topic extraction.
func ExtractWeightedTopics(findings []*memory.Finding, maxTopics int, halfLifeDays float64) []WeightedTopic {
	if maxTopics <= 0 {
		maxTopics = 20
	}
	if halfLifeDays <= 0 {
		halfLifeDays = 30
	}

	now := time.Now()
	docCount := float64(len(findings))
	if docCount == 0 {
		return nil
	}

	// Step 1: Build document-term matrix
	// Each finding is a "document", terms come from tags + key words
	termDocFreq := make(map[string]int)     // in how many docs does this term appear
	termFreq := make(map[string]float64)    // total weighted frequency across all docs
	termRecency := make(map[string]float64) // most recent occurrence per term

	lambda := math.Ln2 / halfLifeDays

	for _, f := range findings {
		terms := extractTerms(f)
		seen := make(map[string]bool)

		age := now.Sub(f.UpdatedAt).Hours() / 24
		timeWeight := math.Exp(-lambda * age)

		for _, t := range terms {
			termFreq[t] += timeWeight
			if !seen[t] {
				termDocFreq[t]++
				seen[t] = true
			}
			// Track highest recency for this term
			if timeWeight > termRecency[t] {
				termRecency[t] = timeWeight
			}
		}
	}

	// Step 2: Compute TF-IDF scores
	var topics []WeightedTopic
	for term, tf := range termFreq {
		df := float64(termDocFreq[term])
		idf := math.Log(1 + docCount/df)

		tfidf := tf * idf
		recency := termRecency[term]
		final := tfidf * (0.7 + 0.3*recency)

		topics = append(topics, WeightedTopic{
			Term:       term,
			TfIdf:      tfidf,
			Recency:    recency,
			FinalScore: final,
		})
	}

	sort.Slice(topics, func(i, j int) bool {
		return topics[i].FinalScore > topics[j].FinalScore
	})

	if len(topics) > maxTopics {
		topics = topics[:maxTopics]
	}

	return topics
}

// CrossDomainPatterns finds terms that appear significantly across multiple domains.
func CrossDomainPatterns(findings []*memory.Finding, minDomains int) []CrossDomainTopic {
	if minDomains <= 0 {
		minDomains = 2
	}

	// term -> set of domains it appears in
	termDomains := make(map[string]map[string]int)

	for _, f := range findings {
		d := f.Domain
		if d == "" {
			d = "general"
		}
		for _, t := range extractTerms(f) {
			if termDomains[t] == nil {
				termDomains[t] = make(map[string]int)
			}
			termDomains[t][d]++
		}
	}

	var results []CrossDomainTopic
	for term, domains := range termDomains {
		if len(domains) >= minDomains {
			var domainList []string
			totalCount := 0
			for d, c := range domains {
				domainList = append(domainList, d)
				totalCount += c
			}
			sort.Strings(domainList)
			results = append(results, CrossDomainTopic{
				Term:       term,
				Domains:    domainList,
				TotalCount: totalCount,
			})
		}
	}

	sort.Slice(results, func(i, j int) bool {
		return results[i].TotalCount > results[j].TotalCount
	})

	return results
}

// CrossDomainTopic is a pattern that spans multiple domains.
type CrossDomainTopic struct {
	Term       string   `json:"term"`
	Domains    []string `json:"domains"`
	TotalCount int      `json:"total_count"`
}

func extractTerms(f *memory.Finding) []string {
	var terms []string

	// Tags as terms
	for _, tag := range strings.Split(f.Tags, ",") {
		t := strings.ToLower(strings.TrimSpace(tag))
		if t != "" && !tfidfStopWords[t] {
			terms = append(terms, t)
		}
	}

	// Key words as terms
	words := strings.FieldsFunc(f.Key, func(r rune) bool {
		return r == '-' || r == '_' || r == '/' || r == ':' || r == ' ' || r == '.'
	})
	for _, w := range words {
		w = strings.ToLower(w)
		if len(w) > 2 && !tfidfStopWords[w] {
			terms = append(terms, w)
		}
	}

	return terms
}

// FormatWeightedTopicsForIdentity produces a markdown section for evolved IDENTITY.md.
func FormatWeightedTopicsForIdentity(topics []WeightedTopic) string {
	if len(topics) == 0 {
		return ""
	}

	var sb strings.Builder
	sb.WriteString("### Weighted Topics (TF-IDF)\n")
	for _, t := range topics {
		recencyLabel := "recent"
		if t.Recency < 0.3 {
			recencyLabel = "aging"
		} else if t.Recency < 0.7 {
			recencyLabel = "moderate"
		}
		sb.WriteString(fmt.Sprintf("- **%s** (score: %.2f, %s)\n", t.Term, t.FinalScore, recencyLabel))
	}
	sb.WriteString("\n")
	return sb.String()
}

// FormatCrossDomainForIdentity produces a section for cross-domain patterns.
func FormatCrossDomainForIdentity(patterns []CrossDomainTopic) string {
	if len(patterns) == 0 {
		return ""
	}

	var sb strings.Builder
	sb.WriteString("### Cross-Domain Patterns\n")
	sb.WriteString("*These topics appear across multiple domains — likely systemic patterns.*\n\n")
	for i, p := range patterns {
		if i >= 15 {
			break
		}
		sb.WriteString(fmt.Sprintf("- **%s** spans [%s] (seen %d times)\n",
			p.Term, strings.Join(p.Domains, ", "), p.TotalCount))
	}
	sb.WriteString("\n")
	return sb.String()
}
