package chunk

import (
	"strings"
	"testing"
)

func linesOf(messages ...string) []Line {
	lines := make([]Line, len(messages))
	for i, m := range messages {
		lines[i] = Line{Message: m}
	}
	return lines
}

func TestCleanLineStripsANSI(t *testing.T) {
	if got := CleanLine("\x1b[31mError\x1b[0m failed  "); got != "Error failed" {
		t.Fatalf("expected %q, got %q", "Error failed", got)
	}
}

func TestChunkLinesGroupsAndPreservesIndexes(t *testing.T) {
	msgs := make([]Line, 100)
	for i := range msgs {
		msgs[i] = Line{Message: strings.Repeat("x", 40)}
	}
	chunks := ChunkLines(msgs, Options{MaxChars: 500, OverlapLines: 2})
	if len(chunks) <= 1 {
		t.Fatalf("expected multiple chunks, got %d", len(chunks))
	}
	for i, c := range chunks {
		if c.ChunkIndex != i {
			t.Fatalf("chunk %d has index %d", i, c.ChunkIndex)
		}
		if c.EndLine < c.StartLine {
			t.Fatalf("chunk %d endLine < startLine", i)
		}
		if len(c.Content) > 700 {
			t.Fatalf("chunk %d too large: %d chars", i, len(c.Content))
		}
	}
	if chunks[0].StartLine != 0 {
		t.Fatalf("first chunk should start at line 0, got %d", chunks[0].StartLine)
	}
}

func TestChunkLinesSkipsEmptyButKeepsIndexes(t *testing.T) {
	chunks := ChunkLines(linesOf("", "Cannot find module \"@/lib/utils\"", "   "), Options{})
	if len(chunks) != 1 {
		t.Fatalf("expected 1 chunk, got %d", len(chunks))
	}
	if chunks[0].StartLine != 1 || chunks[0].EndLine != 1 {
		t.Fatalf("expected lines 1-1, got %d-%d", chunks[0].StartLine, chunks[0].EndLine)
	}
}

func TestChunkLinesEmptyInput(t *testing.T) {
	if got := ChunkLines(nil, Options{}); len(got) != 0 {
		t.Fatalf("expected no chunks, got %d", len(got))
	}
	if got := ChunkLines(linesOf("  "), Options{}); len(got) != 0 {
		t.Fatalf("expected no chunks for blank lines, got %d", len(got))
	}
}

func TestBuildDiagnosisQueryPrefersErrorLines(t *testing.T) {
	query := BuildDiagnosisQuery(linesOf(
		"installing dependencies...",
		"Error: Cannot find module \"@/lib/utils\"",
		"ELIFECYCLE Command failed with exit code 1",
	))
	if !strings.Contains(query, "Cannot find module") {
		t.Fatalf("query should contain error line, got %q", query)
	}
	if !strings.Contains(query, "exit code 1") {
		t.Fatalf("query should contain exit code line, got %q", query)
	}
	if strings.Contains(query, "installing dependencies") {
		t.Fatalf("query should not contain generic lines, got %q", query)
	}
}
