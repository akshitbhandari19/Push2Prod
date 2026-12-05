package generate

import (
	"strings"
	"testing"
)

func evidence(content string) []Evidence {
	return []Evidence{{
		ChunkID: "c1", Content: content, StartLine: 0, EndLine: 2,
		Source: "hybrid", Score: 0.1,
	}}
}

func TestHeuristicDetectsOOM(t *testing.T) {
	g := NewHeuristicGenerator()
	d, err := g.Generate("Killed exit code 137",
		evidence("FATAL ERROR: Reached heap limit Allocation failed - JavaScript heap out of memory"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.ToLower(d.RootCause), "memory") {
		t.Fatalf("expected memory root cause, got %q", d.RootCause)
	}
	if !strings.Contains(d.SuggestedFix, "MEMORY_LIMIT") {
		t.Fatalf("expected MEMORY_LIMIT fix, got %q", d.SuggestedFix)
	}
	if d.Confidence < 0.8 {
		t.Fatalf("expected high confidence, got %v", d.Confidence)
	}
}

func TestHeuristicExtractsMissingModule(t *testing.T) {
	g := NewHeuristicGenerator()
	d, err := g.Generate("Cannot find module '@/lib/utils'",
		evidence("Error: Cannot find module '@/lib/utils'\nRequire stack: src/app/page.tsx"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(d.RootCause, "@/lib/utils") {
		t.Fatalf("expected module name in root cause, got %q", d.RootCause)
	}
	if d.Confidence < 0.85 {
		t.Fatalf("expected confidence >= 0.85, got %v", d.Confidence)
	}
}

func TestHeuristicFallsBackOnUnknownPatterns(t *testing.T) {
	g := NewHeuristicGenerator()
	d, err := g.Generate("something weird happened",
		evidence("weird failure nobody has seen before"))
	if err != nil {
		t.Fatal(err)
	}
	if d.Confidence > 0.5 {
		t.Fatalf("unknown pattern should be low confidence, got %v", d.Confidence)
	}
}
