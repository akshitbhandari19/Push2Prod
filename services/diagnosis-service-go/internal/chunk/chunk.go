// Package chunk turns raw build-log lines into embedding-ready chunks.
//
// Port of the TypeScript prototype (services/diagnosis-service/src/lib/chunk.ts).
// Lines are grouped so error blocks and stack traces stay together, chunk size
// is bounded (token cost control), and the last overlap lines repeat into the
// next chunk so context crossing a boundary is not lost. Original line
// indexes are preserved so evidence can point back to the raw logs.
package chunk

import (
	"regexp"
	"strings"
)

// Line is one raw BuildLog row (message only — indexes come from slice order).
type Line struct {
	Message string
}

// Chunk is one embeddable unit that gets stored in BuildLogChunk.
type Chunk struct {
	Content    string
	ChunkIndex int
	StartLine  int // 0-based index into the original log lines
	EndLine    int // inclusive
}

// Options tunes ChunkLines. Zero values fall back to defaults.
type Options struct {
	MaxChars     int // ~4 chars ≈ 1 token; 1400 ≈ 350 tokens
	OverlapLines int
}

const (
	defaultMaxChars     = 1400
	defaultOverlapLines = 2
)

// ANSI escape codes (colors) pollute embeddings — strip them first.
var ansiEscapeRegex = regexp.MustCompile("\x1b\\[[0-9;]*m")

// CleanLine strips ANSI codes and trailing whitespace from one log line.
func CleanLine(raw string) string {
	return strings.TrimRight(ansiEscapeRegex.ReplaceAllString(raw, ""), " \t\r")
}

func splitLongLine(line string, maxChars int) []string {
	if len(line) <= maxChars {
		return []string{line}
	}
	var pieces []string
	for i := 0; i < len(line); i += maxChars {
		end := i + maxChars
		if end > len(line) {
			end = len(line)
		}
		pieces = append(pieces, line[i:end])
	}
	return pieces
}

// ChunkLines groups log lines into bounded chunks with overlap.
// Empty lines are skipped but original indexes are preserved.
func ChunkLines(lines []Line, opts Options) []Chunk {
	maxChars := opts.MaxChars
	if maxChars <= 0 {
		maxChars = defaultMaxChars
	}
	overlapLines := opts.OverlapLines
	if overlapLines < 0 {
		overlapLines = defaultOverlapLines
	}

	type normalizedLine struct {
		text      string
		lineIndex int
	}
	var normalized []normalizedLine
	for idx, line := range lines {
		cleaned := CleanLine(line.Message)
		if strings.TrimSpace(cleaned) == "" {
			continue
		}
		for _, piece := range splitLongLine(cleaned, maxChars) {
			normalized = append(normalized, normalizedLine{text: piece, lineIndex: idx})
		}
	}
	if len(normalized) == 0 {
		return nil
	}

	var chunks []Chunk
	var current []normalizedLine
	currentChars := 0

	flush := func() {
		if len(current) == 0 {
			return
		}
		texts := make([]string, len(current))
		for i, l := range current {
			texts[i] = l.text
		}
		chunks = append(chunks, Chunk{
			Content:    strings.Join(texts, "\n"),
			ChunkIndex: len(chunks),
			StartLine:  current[0].lineIndex,
			EndLine:    current[len(current)-1].lineIndex,
		})
	}

	for _, line := range normalized {
		if len(current) > 0 && currentChars+len(line.text) > maxChars {
			var overlap []normalizedLine
			if overlapLines > 0 && len(current) > overlapLines {
				overlap = current[len(current)-overlapLines:]
			} else if overlapLines > 0 {
				overlap = current
			}
			flush()
			current = append([]normalizedLine{}, overlap...)
			currentChars = 0
			for _, l := range current {
				currentChars += len(l.text) + 1
			}
		}
		current = append(current, line)
		currentChars += len(line.text) + 1
	}
	flush()

	return chunks
}

var errorLineRegex = regexp.MustCompile(`(?i)(error|failed|exception|Cannot find|Module not found|ERR_[A-Z_]+|OOM|out of memory|killed|exit code|SyntaxError|TypeError|ReferenceError|ENOENT|EACCES)`)

// ExtractErrorLines returns cleaned lines matching error patterns (last maxLines).
func ExtractErrorLines(lines []Line, maxLines int) []string {
	if maxLines <= 0 {
		maxLines = 20
	}
	var errorLines []string
	for _, l := range lines {
		cleaned := CleanLine(l.Message)
		if strings.TrimSpace(cleaned) == "" {
			continue
		}
		if errorLineRegex.MatchString(cleaned) {
			errorLines = append(errorLines, cleaned)
		}
	}
	if len(errorLines) > maxLines {
		errorLines = errorLines[len(errorLines)-maxLines:]
	}
	return errorLines
}

// BuildDiagnosisQuery builds the retrieval query: error lines, or the last
// 20 cleaned lines as a best-effort fallback when no error line matched.
func BuildDiagnosisQuery(lines []Line) string {
	errorLines := ExtractErrorLines(lines, 20)
	if len(errorLines) > 0 {
		return strings.Join(errorLines, "\n")
	}
	var cleaned []string
	for _, l := range lines {
		c := CleanLine(l.Message)
		if strings.TrimSpace(c) != "" {
			cleaned = append(cleaned, c)
		}
	}
	if len(cleaned) > 20 {
		cleaned = cleaned[len(cleaned)-20:]
	}
	return strings.Join(cleaned, "\n")
}
