// Package embeddings provides the text→vector provider abstraction.
//
// Port of the TypeScript prototype (services/diagnosis-service/src/lib/embeddings.ts).
// The hash provider uses the exact same FNV-1a feature-hashing as the TS
// version, so vectors are identical across languages — the golden-set eval
// numbers carry over. With OPENAI_API_KEY set, real semantic embeddings
// (text-embedding-3-small) are used instead.
package embeddings

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Dimensions is fixed at 1536 because the DB column is vector(1536).
// Changing the model means a migration plus re-embedding every chunk.
const Dimensions = 1536

// Provider embeds texts into vectors.
type Provider interface {
	Name() string
	Dimensions() int
	Embed(texts []string) ([][]float64, error)
}

// ----------------------------------------------------------------------------
// HashEmbeddingProvider — offline fallback (feature hashing, lexical)
// ----------------------------------------------------------------------------

// HashProvider is deterministic and dependency-free. It is lexical, not
// semantic — its name ("local-hash") says so in every log line.
type HashProvider struct{}

// NewHashProvider returns the offline hash embedding provider.
func NewHashProvider() *HashProvider { return &HashProvider{} }

func (p *HashProvider) Name() string    { return "local-hash" }
func (p *HashProvider) Dimensions() int { return Dimensions }
func (p *HashProvider) Embed(texts []string) ([][]float64, error) {
	vectors := make([][]float64, len(texts))
	for i, text := range texts {
		vectors[i] = hashToVector(text, Dimensions)
	}
	return vectors, nil
}

func fnv1aHash(input string) uint32 {
	var hash uint32 = 0x811c9dc5
	for i := 0; i < len(input); i++ {
		hash ^= uint32(input[i])
		hash *= 0x01000193
	}
	return hash
}

var tokenRegex = regexp.MustCompile(`[a-z0-9@/._-]+`)

func tokenize(text string) []string {
	return tokenRegex.FindAllString(strings.ToLower(text), -1)
}

func hashToVector(text string, dimensions int) []float64 {
	vector := make([]float64, dimensions)
	tokens := tokenize(text)

	addFeature := func(feature string, weight float64) {
		vector[fnv1aHash(feature)%uint32(dimensions)] += weight
	}

	counts := make(map[string]int)
	for _, token := range tokens {
		counts[token]++
	}
	for token, count := range counts {
		addFeature(token, 1+math.Log(float64(count)))
	}
	// Bigrams give phrase-level signal ("module not")
	for i := 0; i < len(tokens)-1; i++ {
		addFeature(tokens[i]+" "+tokens[i+1], 0.5)
	}

	return l2Normalize(vector)
}

func l2Normalize(vector []float64) []float64 {
	var normSq float64
	for _, v := range vector {
		normSq += v * v
	}
	norm := math.Sqrt(normSq)
	if norm == 0 {
		return vector
	}
	out := make([]float64, len(vector))
	for i, v := range vector {
		out[i] = v / norm
	}
	return out
}

// CosineSimilarity returns the cosine similarity between two vectors.
func CosineSimilarity(a, b []float64) (float64, error) {
	if len(a) != len(b) {
		return 0, fmt.Errorf("vector dimensions mismatch: %d vs %d", len(a), len(b))
	}
	var dot, normA, normB float64
	for i := range a {
		dot += a[i] * b[i]
		normA += a[i] * a[i]
		normB += b[i] * b[i]
	}
	if normA == 0 || normB == 0 {
		return 0, nil
	}
	return dot / (math.Sqrt(normA) * math.Sqrt(normB)), nil
}

// ----------------------------------------------------------------------------
// OpenAIEmbeddingProvider — real semantic embeddings (plain net/http, no SDK)
// ----------------------------------------------------------------------------

// OpenAIProvider calls an OpenAI-compatible embeddings endpoint.
type OpenAIProvider struct {
	apiKey     string
	model      string
	baseURL    string
	dimensions int
	httpClient *http.Client
}

// NewOpenAIProvider builds the OpenAI embeddings provider.
func NewOpenAIProvider(apiKey, model, baseURL string) *OpenAIProvider {
	if model == "" {
		model = "text-embedding-3-small"
	}
	if baseURL == "" {
		baseURL = "https://api.openai.com/v1"
	}
	return &OpenAIProvider{
		apiKey:     apiKey,
		model:      model,
		baseURL:    strings.TrimRight(baseURL, "/"),
		dimensions: Dimensions,
		httpClient: &http.Client{Timeout: 60 * time.Second},
	}
}

func (p *OpenAIProvider) Name() string    { return "openai:" + p.model }
func (p *OpenAIProvider) Dimensions() int { return p.dimensions }

type embeddingsRequest struct {
	Model      string   `json:"model"`
	Input      []string `json:"input"`
	Dimensions int      `json:"dimensions"`
}

type embeddingsResponse struct {
	Data []struct {
		Embedding []float64 `json:"embedding"`
		Index     int       `json:"index"`
	} `json:"data"`
}

func (p *OpenAIProvider) Embed(texts []string) ([][]float64, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	body, err := json.Marshal(embeddingsRequest{
		Model:      p.model,
		Input:      texts,
		Dimensions: p.dimensions,
	})
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequest(http.MethodPost, p.baseURL+"/embeddings", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+p.apiKey)

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("embedding request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		buf := new(bytes.Buffer)
		_, _ = buf.ReadFrom(resp.Body)
		detail := buf.String()
		if len(detail) > 200 {
			detail = detail[:200]
		}
		return nil, fmt.Errorf("embedding API failed (%d): %s", resp.StatusCode, detail)
	}

	var decoded embeddingsResponse
	if err := json.NewDecoder(resp.Body).Decode(&decoded); err != nil {
		return nil, fmt.Errorf("decode embeddings response: %w", err)
	}
	// API order is not guaranteed — restore input order via index.
	sort.Slice(decoded.Data, func(i, j int) bool { return decoded.Data[i].Index < decoded.Data[j].Index })
	vectors := make([][]float64, len(decoded.Data))
	for i, d := range decoded.Data {
		vectors[i] = d.Embedding
	}
	return vectors, nil
}

// ----------------------------------------------------------------------------
// Factory
// ----------------------------------------------------------------------------

// FromEnv picks the provider from environment: EMBEDDING_PROVIDER=hash forces
// offline; otherwise OPENAI_API_KEY selects semantic embeddings.
func FromEnv() Provider {
	forced := strings.ToLower(os.Getenv("EMBEDDING_PROVIDER"))
	apiKey := os.Getenv("OPENAI_API_KEY")

	if forced == "hash" {
		return NewHashProvider()
	}
	if apiKey != "" && forced != "local" {
		return NewOpenAIProvider(apiKey, os.Getenv("OPENAI_EMBEDDING_MODEL"), os.Getenv("OPENAI_BASE_URL"))
	}
	return NewHashProvider()
}

// ToVectorLiteral formats a vector as a pgvector literal "[0.1,0.2,...]".
func ToVectorLiteral(vector []float64) string {
	parts := make([]string, len(vector))
	for i, v := range vector {
		parts[i] = fmt.Sprintf("%v", v)
	}
	return "[" + strings.Join(parts, ",") + "]"
}
