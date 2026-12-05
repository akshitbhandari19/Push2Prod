package embeddings

import (
	"math"
	"testing"
)

func TestHashProviderDeterministicAndNormalized(t *testing.T) {
	provider := NewHashProvider()
	vectors, err := provider.Embed([]string{
		"Cannot find module \"@/lib/utils\"",
		"Cannot find module \"@/lib/utils\"",
		"build succeeded with no warnings",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(vectors[0]) != Dimensions {
		t.Fatalf("expected %d dims, got %d", Dimensions, len(vectors[0]))
	}
	same, err := CosineSimilarity(vectors[0], vectors[1])
	if err != nil {
		t.Fatal(err)
	}
	if same != 1 {
		t.Fatalf("identical text should have cosine 1, got %v", same)
	}
	different, err := CosineSimilarity(vectors[0], vectors[2])
	if err != nil {
		t.Fatal(err)
	}
	if different >= 1 {
		t.Fatalf("unrelated text should not be identical, got %v", different)
	}
	var normSq float64
	for _, v := range vectors[0] {
		normSq += v * v
	}
	if math.Abs(math.Sqrt(normSq)-1) > 1e-9 {
		t.Fatalf("expected unit norm, got %v", math.Sqrt(normSq))
	}
}

func TestCosineSimilarityDimensionMismatch(t *testing.T) {
	if _, err := CosineSimilarity([]float64{1, 2}, []float64{1, 2, 3}); err == nil {
		t.Fatal("expected error on dimension mismatch")
	}
}
