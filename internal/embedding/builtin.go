package embedding

import (
	"hash/fnv"
	"math"
	"strings"
	"unicode"
)

const defaultDimensions = 384

// BuiltinProvider implements a pure-Go TF-IDF hashing vectorizer.
// It maps text tokens to a fixed-dimension vector via feature hashing (FNV-1a),
// applies term-frequency weighting, and L2-normalizes the output.
// Zero external dependencies -- works out of the box.
type BuiltinProvider struct {
	dimensions int
}

// NewBuiltinProvider creates a new built-in TF-IDF embedding provider.
func NewBuiltinProvider(dimensions int) (*BuiltinProvider, error) {
	if dimensions <= 0 {
		dimensions = defaultDimensions
	}
	return &BuiltinProvider{dimensions: dimensions}, nil
}

func (p *BuiltinProvider) Generate(text string) ([]float32, error) {
	tokens := tokenize(text)
	if len(tokens) == 0 {
		vec := make([]float32, p.dimensions)
		return vec, nil
	}

	tf := make(map[string]int, len(tokens))
	for _, t := range tokens {
		tf[t]++
	}

	vec := make([]float32, p.dimensions)
	totalTokens := float32(len(tokens))

	for term, count := range tf {
		idx := hashToIndex(term, p.dimensions)
		sign := hashSign(term)
		weight := float32(count) / totalTokens
		vec[idx] += sign * weight
	}

	l2Normalize(vec)
	return vec, nil
}

func (p *BuiltinProvider) Close() error {
	return nil
}

// Dimensions returns the vector dimension this provider produces.
func (p *BuiltinProvider) Dimensions() int {
	return p.dimensions
}

func tokenize(text string) []string {
	lower := strings.ToLower(text)

	words := strings.FieldsFunc(lower, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})

	tokens := make([]string, 0, len(words))
	for _, w := range words {
		if len(w) < 2 || stopWords[w] {
			continue
		}
		tokens = append(tokens, w)
	}
	return tokens
}

// hashToIndex maps a token to a bucket index using FNV-1a.
func hashToIndex(token string, dimensions int) int {
	h := fnv.New32a()
	h.Write([]byte(token))
	return int(h.Sum32()) % dimensions
}

// hashSign assigns +1 or -1 to a token to reduce hash collisions (signed hashing trick).
func hashSign(token string) float32 {
	h := fnv.New32()
	h.Write([]byte(token))
	if h.Sum32()%2 == 0 {
		return 1.0
	}
	return -1.0
}

func l2Normalize(vec []float32) {
	var sum float64
	for _, v := range vec {
		sum += float64(v) * float64(v)
	}
	if sum == 0 {
		return
	}
	norm := float32(math.Sqrt(sum))
	for i := range vec {
		vec[i] /= norm
	}
}

var stopWords = map[string]bool{
	"a": true, "an": true, "and": true, "are": true, "as": true,
	"at": true, "be": true, "by": true, "for": true, "from": true,
	"has": true, "he": true, "in": true, "is": true, "it": true,
	"its": true, "of": true, "on": true, "or": true, "she": true,
	"that": true, "the": true, "to": true, "was": true, "were": true,
	"will": true, "with": true, "this": true, "but": true, "they": true,
	"have": true, "had": true, "not": true, "been": true, "each": true,
	"which": true, "do": true, "does": true, "did": true, "if": true,
	"then": true, "than": true, "so": true, "no": true, "we": true,
	"our": true, "can": true, "would": true, "there": true, "their": true,
	"what": true, "about": true, "up": true, "out": true, "who": true,
	"when": true, "where": true, "how": true, "all": true, "you": true,
	"your": true, "i": true, "me": true, "my": true, "am": true,
}
