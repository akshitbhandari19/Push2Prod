// Package generate is the generation stage: retrieved evidence -> diagnosis.
//
// Port of the TypeScript prototype (services/diagnosis-service/src/lib/generate.ts).
// Two implementations behind one interface:
//
//   - HeuristicGenerator (always available): deterministic rule-based
//     diagnosis over error patterns. Works offline, output stays grounded
//     in evidence text.
//   - OpenAIGenerator: LLM with numbered evidence context, strict JSON
//     output, and an explicit "never invent beyond evidence" instruction.
package generate

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"
)

// Evidence is one retrieved chunk cited by the diagnosis. JSON shape matches
// the TypeScript contract (@push2prod/contracts DiagnosisEvidenceSchema).
type Evidence struct {
	ChunkID   string  `json:"chunkId"`
	Content   string  `json:"content"`
	StartLine int     `json:"startLine"`
	EndLine   int     `json:"endLine"`
	Source    string  `json:"source"` // vector | keyword | hybrid
	Score     float64 `json:"score"`
}

// Diagnosis is the structured generation output before persistence.
type Diagnosis struct {
	RootCause    string
	SuggestedFix string
	Confidence   float64 // 0..1
}

// Generator produces a diagnosis from a query and retrieved evidence.
type Generator interface {
	Name() string
	Generate(query string, evidence []Evidence) (Diagnosis, error)
}

func clampConfidence(value float64, fallback float64) float64 {
	if value != value { // NaN guard
		return fallback
	}
	if value < 0 {
		return 0
	}
	if value > 1 {
		return 1
	}
	return value
}

// ----------------------------------------------------------------------------
// Heuristic fallback generator (deterministic, offline)
// ----------------------------------------------------------------------------

type heuristicRule struct {
	pattern    *regexp.Regexp
	confidence float64
	rootCause  func(match []string) string
	fix        func(match []string) string
}

var heuristicRules = []heuristicRule{
	{
		pattern:    regexp.MustCompile(`(?i)(out of memory|heap out of memory|OOM|Killed|exit code 137|SIGKILL)`),
		confidence: 0.85,
		rootCause: func(_ []string) string {
			return "Build process memory limit exceed ho gayi (OOM Killer — exit code 137). " +
				"Compiler (Next.js/V8) free-tier EC2 ki 1GB RAM + cgroup limit se zyada kha raha tha."
		},
		fix: func(_ []string) string {
			return "BUILD_MEMORY_LIMIT badhao ya swap increase karo; NEXT_CPU_COUNT=1 rakhke single-worker build " +
				"chalao aur NODE_OPTIONS=\"--max-old-space-size=1536\" set karo taaki heap swap use kare."
		},
	},
	{
		pattern:    regexp.MustCompile(`(?i)Cannot find module ['"]([^'"]+)['"]`),
		confidence: 0.9,
		rootCause: func(m []string) string {
			return fmt.Sprintf("Module \"%s\" resolve nahi ho raha — dependency missing hai ya path alias galat hai.", m[1])
		},
		fix: func(m []string) string {
			return fmt.Sprintf("\"%s\" install karo (package hai toh), ya path alias (tsconfig paths / vite alias) verify karo "+
				"ki target file repo mein exist karti hai.", m[1])
		},
	},
	{
		pattern:    regexp.MustCompile(`(?i)(ERR_MODULE_NOT_FOUND|Module not found:?)\s*['"]?([^\s'"]+)?`),
		confidence: 0.85,
		rootCause: func(m []string) string {
			module := "unknown module"
			if len(m) > 2 && m[2] != "" {
				module = m[2]
			}
			return fmt.Sprintf("Runtime resolution fail: \"%s\" node_modules mein nahi mili.", module)
		},
		fix: func(_ []string) string {
			return "package.json mein dependency declare hai ya nahi check karo; agar lockfile purana hai toh " +
				"pnpm install fresh chalao (build-runner cache stale ho sakta hai)."
		},
	},
	{
		pattern:    regexp.MustCompile(`(?i)(SyntaxError|Parsing error|Unexpected token)[^\n]*`),
		confidence: 0.8,
		rootCause: func(m []string) string {
			return fmt.Sprintf("Syntax/parse error build fail kar raha hai: %s", truncate(m[0], 120))
		},
		fix: func(_ []string) string {
			return "Error mein di gayi file:line pe syntax check karo — stray character, mismatch brace, " +
				"ya unsupported syntax (galat Node/target version) common causes hain."
		},
	},
	{
		pattern:    regexp.MustCompile(`(?i)(ENOENT|no such file or directory)[^\n]*`),
		confidence: 0.8,
		rootCause: func(m []string) string {
			return fmt.Sprintf("Required file/directory build environment mein missing hai: %s", truncate(m[0], 120))
		},
		fix: func(_ []string) string {
			return "Output directory/env file path verify karo; .gitignore mein excluded file build mein chahiye " +
				"toh use repo mein commit karo ya build command se generate karo."
		},
	},
	{
		pattern:    regexp.MustCompile(`(?i)(EACCES|permission denied)`),
		confidence: 0.75,
		rootCause: func(_ []string) string {
			return "Permission denied — build-runner container ko file/directory access nahi mila."
		},
		fix: func(_ []string) string {
			return "Shell scripts ko executable (chmod +x) karo; outputDir permissions aur rootDir path " +
				"container ke andar sahi hain ya nahi verify karo."
		},
	},
	{
		pattern:    regexp.MustCompile(`(?i)(Type error|TypeError)[^\n]*`),
		confidence: 0.7,
		rootCause: func(m []string) string {
			return fmt.Sprintf("TypeScript type error: %s", truncate(m[0], 150))
		},
		fix: func(_ []string) string {
			return "Error mein batayi gayi file pe type mismatch fix karo; agar third-party types hain toh " +
				"@types package install karo. `next build` type-check skip karna last resort hai."
		},
	},
	{
		pattern:    regexp.MustCompile(`(?i)(fetch failed|ENOTFOUND|ETIMEDOUT|network|registry)`),
		confidence: 0.65,
		rootCause: func(_ []string) string {
			return "Network/registry unreachable — dependencies download nahi ho payi (npm registry ya git host)."
		},
		fix: func(_ []string) string {
			return "Build-runner ka outbound network check karo (npm registry/GitHub reachable hai?). " +
				"Transient ho toh redeploy karo; baar-baar ho toh registry mirror configure karo."
		},
	},
}

func truncate(s string, max int) string {
	if len(s) > max {
		return s[:max]
	}
	return s
}

var errorishLineRegex = regexp.MustCompile(`(?i)(error|failed|exception|Cannot find|not found)`)

func firstErrorLine(evidence []Evidence) string {
	for _, chunk := range evidence {
		for _, line := range strings.Split(chunk.Content, "\n") {
			if errorishLineRegex.MatchString(line) {
				return strings.TrimSpace(line)
			}
		}
	}
	if len(evidence) > 0 {
		lines := strings.Split(evidence[0].Content, "\n")
		if len(lines) > 0 {
			return strings.TrimSpace(lines[0])
		}
	}
	return "Unknown build error"
}

// HeuristicGenerator is the deterministic offline diagnosis generator.
type HeuristicGenerator struct{}

// NewHeuristicGenerator returns the heuristic generator.
func NewHeuristicGenerator() *HeuristicGenerator { return &HeuristicGenerator{} }

func (g *HeuristicGenerator) Name() string { return "fallback:heuristic" }

// Generate diagnoses purely from patterns found in query + evidence.
func (g *HeuristicGenerator) Generate(query string, evidence []Evidence) (Diagnosis, error) {
	var sb strings.Builder
	sb.WriteString(query)
	for _, e := range evidence {
		sb.WriteString("\n")
		sb.WriteString(e.Content)
	}
	haystack := sb.String()

	for _, rule := range heuristicRules {
		if match := rule.pattern.FindStringSubmatch(haystack); match != nil {
			return Diagnosis{
				RootCause:    rule.rootCause(match),
				SuggestedFix: rule.fix(match),
				Confidence:   rule.confidence,
			}, nil
		}
	}

	evidenceNote := "?"
	if len(evidence) > 0 {
		evidenceNote = fmt.Sprintf("%d–%d", evidence[0].StartLine, evidence[0].EndLine)
	}
	return Diagnosis{
		RootCause: fmt.Sprintf("Build fail hua. Sabse relevant log line: \"%s\"", firstErrorLine(evidence)),
		SuggestedFix: fmt.Sprintf(
			"Upar di gayi log lines (lines %s) padho — error wahi se shuru hua hai. Agar pattern baar-baar aaye toh use is diagnosis "+
				"mein naye heuristic rule ke liye candidate samjho.", evidenceNote),
		Confidence: 0.35,
	}, nil
}

// ----------------------------------------------------------------------------
// OpenAI LLM generator (plain net/http, no SDK dependency)
// ----------------------------------------------------------------------------

// OpenAIGenerator calls an OpenAI-compatible chat completions endpoint.
type OpenAIGenerator struct {
	apiKey     string
	model      string
	baseURL    string
	httpClient *http.Client
}

// NewOpenAIGenerator builds the OpenAI diagnosis generator.
func NewOpenAIGenerator(apiKey, model, baseURL string) *OpenAIGenerator {
	if model == "" {
		model = "gpt-4o-mini"
	}
	if baseURL == "" {
		baseURL = "https://api.openai.com/v1"
	}
	return &OpenAIGenerator{
		apiKey:     apiKey,
		model:      model,
		baseURL:    strings.TrimRight(baseURL, "/"),
		httpClient: &http.Client{Timeout: 120 * time.Second},
	}
}

func (g *OpenAIGenerator) Name() string { return "openai:" + g.model }

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatRequest struct {
	Model          string            `json:"model"`
	Temperature    float64           `json:"temperature"`
	ResponseFormat map[string]string `json:"response_format"`
	Messages       []chatMessage     `json:"messages"`
}

type chatResponse struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
}

func (g *OpenAIGenerator) Generate(query string, evidence []Evidence) (Diagnosis, error) {
	parts := make([]string, len(evidence))
	for i, chunk := range evidence {
		parts[i] = fmt.Sprintf("[Evidence %d | source lines %d-%d | via %s]\n%s",
			i+1, chunk.StartLine, chunk.EndLine, chunk.Source, chunk.Content)
	}
	context := strings.Join(parts, "\n\n---\n\n")

	payload, err := json.Marshal(chatRequest{
		Model:          g.model,
		Temperature:    0.2, // diagnosis factual honi chahiye, creative nahi
		ResponseFormat: map[string]string{"type": "json_object"},
		Messages: []chatMessage{
			{Role: "system", Content: "You are a build-failure diagnosis assistant for a frontend deployment platform. " +
				"Diagnose ONLY from the provided log evidence. Never invent files, modules, or errors " +
				"that are not in the evidence. Respond with JSON only: " +
				"{\"rootCause\": string, \"suggestedFix\": string, \"confidence\": number 0..1}."},
			{Role: "user", Content: fmt.Sprintf("Build error summary:\n%s\n\nRetrieved log evidence:\n%s", query, context)},
		},
	})
	if err != nil {
		return Diagnosis{}, err
	}

	req, err := http.NewRequest(http.MethodPost, g.baseURL+"/chat/completions", bytes.NewReader(payload))
	if err != nil {
		return Diagnosis{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+g.apiKey)

	resp, err := g.httpClient.Do(req)
	if err != nil {
		return Diagnosis{}, fmt.Errorf("diagnosis LLM request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		buf := new(bytes.Buffer)
		_, _ = buf.ReadFrom(resp.Body)
		detail := buf.String()
		if len(detail) > 200 {
			detail = detail[:200]
		}
		return Diagnosis{}, fmt.Errorf("diagnosis LLM API failed (%d): %s", resp.StatusCode, detail)
	}

	var decoded chatResponse
	if err := json.NewDecoder(resp.Body).Decode(&decoded); err != nil {
		return Diagnosis{}, fmt.Errorf("decode chat response: %w", err)
	}
	raw := ""
	if len(decoded.Choices) > 0 {
		raw = decoded.Choices[0].Message.Content
	}
	jsonStart := strings.Index(raw, "{")
	jsonEnd := strings.LastIndex(raw, "}")
	if jsonStart < 0 || jsonEnd <= jsonStart {
		return Diagnosis{}, fmt.Errorf("diagnosis LLM returned no JSON object")
	}

	var parsed struct {
		RootCause    string  `json:"rootCause"`
		SuggestedFix string  `json:"suggestedFix"`
		Confidence   float64 `json:"confidence"`
	}
	if err := json.Unmarshal([]byte(raw[jsonStart:jsonEnd+1]), &parsed); err != nil {
		return Diagnosis{}, fmt.Errorf("parse diagnosis JSON: %w", err)
	}
	if strings.TrimSpace(parsed.RootCause) == "" {
		parsed.RootCause = "LLM ne root cause specify nahi kiya"
	}
	if strings.TrimSpace(parsed.SuggestedFix) == "" {
		parsed.SuggestedFix = "Evidence log lines manually review karo"
	}

	return Diagnosis{
		RootCause:    parsed.RootCause,
		SuggestedFix: parsed.SuggestedFix,
		Confidence:   clampConfidence(parsed.Confidence, 0.5),
	}, nil
}

// ----------------------------------------------------------------------------
// Factory
// ----------------------------------------------------------------------------

// FromEnv picks the generator: OPENAI_API_KEY selects the LLM unless
// DIAGNOSIS_PROVIDER=heuristic forces the offline fallback.
func FromEnv() Generator {
	apiKey := os.Getenv("OPENAI_API_KEY")
	forced := strings.ToLower(os.Getenv("DIAGNOSIS_PROVIDER"))
	if apiKey != "" && forced != "heuristic" {
		return NewOpenAIGenerator(apiKey, os.Getenv("OPENAI_CHAT_MODEL"), os.Getenv("OPENAI_BASE_URL"))
	}
	return NewHeuristicGenerator()
}
