package embedding

import (
	"math"
	"testing"
)

func TestBuiltinProvider_Deterministic(t *testing.T) {
	p, err := NewBuiltinProvider(384)
	if err != nil {
		t.Fatalf("NewBuiltinProvider: %v", err)
	}

	text := "The authentication service uses JWT tokens for session management"
	v1, err := p.Generate(text)
	if err != nil {
		t.Fatalf("Generate 1: %v", err)
	}
	v2, err := p.Generate(text)
	if err != nil {
		t.Fatalf("Generate 2: %v", err)
	}

	if len(v1) != len(v2) {
		t.Fatalf("dimension mismatch: %d vs %d", len(v1), len(v2))
	}
	for i := range v1 {
		if v1[i] != v2[i] {
			t.Fatalf("vectors differ at index %d: %f vs %f", i, v1[i], v2[i])
		}
	}
}

func TestBuiltinProvider_FixedDimension(t *testing.T) {
	for _, dim := range []int{128, 256, 384, 512} {
		p, _ := NewBuiltinProvider(dim)
		vec, err := p.Generate("some test text here")
		if err != nil {
			t.Fatalf("Generate (dim=%d): %v", dim, err)
		}
		if len(vec) != dim {
			t.Errorf("expected dimension %d, got %d", dim, len(vec))
		}
	}
}

func TestBuiltinProvider_DefaultDimension(t *testing.T) {
	p, _ := NewBuiltinProvider(0)
	vec, _ := p.Generate("test")
	if len(vec) != defaultDimensions {
		t.Errorf("expected default %d dimensions, got %d", defaultDimensions, len(vec))
	}
}

func TestBuiltinProvider_L2Normalized(t *testing.T) {
	p, _ := NewBuiltinProvider(384)
	vec, _ := p.Generate("authentication token expired causing login failure")

	var sumSq float64
	for _, v := range vec {
		sumSq += float64(v) * float64(v)
	}
	norm := math.Sqrt(sumSq)

	if math.Abs(norm-1.0) > 1e-5 {
		t.Errorf("expected L2 norm ~1.0, got %f", norm)
	}
}

func TestBuiltinProvider_EmptyText(t *testing.T) {
	p, _ := NewBuiltinProvider(384)
	vec, err := p.Generate("")
	if err != nil {
		t.Fatalf("Generate empty: %v", err)
	}
	if len(vec) != 384 {
		t.Errorf("expected 384 dimensions for empty text, got %d", len(vec))
	}
	for i, v := range vec {
		if v != 0 {
			t.Fatalf("expected zero vector for empty text, got non-zero at index %d", i)
		}
	}
}

func TestBuiltinProvider_SimilarTextsScoreHigher(t *testing.T) {
	p, _ := NewBuiltinProvider(384)

	vecA, _ := p.Generate("authentication token expired causing login failure")
	vecB, _ := p.Generate("auth token expiry leads to login error")
	vecC, _ := p.Generate("how to make chocolate pancakes at home")

	simAB := cosineSim(vecA, vecB)
	simAC := cosineSim(vecA, vecC)

	t.Logf("Similarity (auth vs auth-similar): %.4f", simAB)
	t.Logf("Similarity (auth vs pancakes):     %.4f", simAC)

	if simAB <= simAC {
		t.Errorf("expected similar texts to score higher: AB=%.4f <= AC=%.4f", simAB, simAC)
	}
}

func TestBuiltinProvider_Close(t *testing.T) {
	p, _ := NewBuiltinProvider(384)
	if err := p.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
}

func TestTokenize(t *testing.T) {
	tokens := tokenize("The Auth-Service uses JWT tokens!")
	expected := map[string]bool{
		"auth": true, "service": true, "uses": true, "jwt": true, "tokens": true,
	}
	for _, tok := range tokens {
		if !expected[tok] {
			t.Errorf("unexpected token: %q", tok)
		}
	}
	for tok := range expected {
		found := false
		for _, got := range tokens {
			if got == tok {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("expected token %q not found", tok)
		}
	}
}

func cosineSim(a, b []float32) float32 {
	if len(a) != len(b) {
		return 0
	}
	var dot, normA, normB float32
	for i := range a {
		dot += a[i] * b[i]
		normA += a[i] * a[i]
		normB += b[i] * b[i]
	}
	if normA == 0 || normB == 0 {
		return 0
	}
	return dot / (float32(math.Sqrt(float64(normA))) * float32(math.Sqrt(float64(normB))))
}
