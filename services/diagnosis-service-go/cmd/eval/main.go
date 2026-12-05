// Command eval runs the golden-set retrieval evaluation offline (in-memory).
//
// Port of scripts/eval-retrieval.mjs — same golden set, same metrics
// (Recall@1/@3 for vector-only, keyword-only IDF, and hybrid RRF).
//
// Usage (from services/diagnosis-service-go):
//
//	go run ./cmd/eval [path-to-golden-set.json]
//
// Default path: ../diagnosis-service/scripts/golden-set.json (TS prototype's set).
package main

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"regexp"
	"sort"
	"strings"

	"push2prod/diagnosis-service-go/internal/embeddings"
	"push2prod/diagnosis-service-go/internal/hybrid"
)

type goldenChunk struct {
	ID      string `json:"id"`
	Content string `json:"content"`
}

type goldenCase struct {
	Name     string        `json:"name"`
	Query    string        `json:"query"`
	Chunks   []goldenChunk `json:"chunks"`
	Relevant []string      `json:"relevant"`
}

type goldenSet struct {
	Cases []goldenCase `json:"cases"`
}

type candidate struct{ id string }

func (c candidate) ID() string { return c.id }

var tokenRegex = regexp.MustCompile(`[a-z0-9@/._-]+`)

func tokenize(text string) map[string]bool {
	set := make(map[string]bool)
	for _, tok := range tokenRegex.FindAllString(strings.ToLower(text), -1) {
		set[tok] = true
	}
	return set
}

func recallAtK(ranked, relevant []string, k int) float64 {
	if len(relevant) == 0 {
		return 1
	}
	top := ranked
	if len(top) > k {
		top = top[:k]
	}
	found := 0
	for _, id := range relevant {
		for _, r := range top {
			if r == id {
				found++
				break
			}
		}
	}
	return float64(found) / float64(len(relevant))
}

func main() {
	path := "../diagnosis-service/scripts/golden-set.json"
	if len(os.Args) > 1 {
		path = os.Args[1]
	}

	data, err := os.ReadFile(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "read golden set: %v\n", err)
		os.Exit(1)
	}
	var golden goldenSet
	if err := json.Unmarshal(data, &golden); err != nil {
		fmt.Fprintf(os.Stderr, "parse golden set: %v\n", err)
		os.Exit(1)
	}

	provider := embeddings.NewHashProvider()
	totals := map[string]map[int]float64{
		"vector": {}, "keyword": {}, "hybrid": {},
	}

	fmt.Printf("Retrieval eval (Go) — %d golden cases (embeddings: %s)\n\n", len(golden.Cases), provider.Name())

	for _, tc := range golden.Cases {
		texts := make([]string, len(tc.Chunks))
		for i, c := range tc.Chunks {
			texts[i] = c.Content
		}
		chunkVectors, err := provider.Embed(texts)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		queryVectors, err := provider.Embed([]string{tc.Query})
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}

		type scored struct {
			id    string
			score float64
		}
		// Vector-only ranking (cosine desc)
		var vectorScored []scored
		for i, c := range tc.Chunks {
			sim, err := embeddings.CosineSimilarity(queryVectors[0], chunkVectors[i])
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			vectorScored = append(vectorScored, scored{c.ID, sim})
		}
		sort.Slice(vectorScored, func(i, j int) bool { return vectorScored[i].score > vectorScored[j].score })
		vectorRanked := make([]string, len(vectorScored))
		for i, s := range vectorScored {
			vectorRanked[i] = s.id
		}

		// Keyword-only ranking (IDF-weighted token overlap — FTS approx)
		queryTokens := tokenize(tc.Query)
		docFreq := make(map[string]int)
		for _, c := range tc.Chunks {
			for tok := range tokenize(c.Content) {
				docFreq[tok]++
			}
		}
		idf := func(tok string) float64 {
			return math.Log(float64(len(tc.Chunks)+1)/float64(docFreq[tok]+1)) + 1
		}
		var keywordScored []scored
		for _, c := range tc.Chunks {
			chunkTokens := tokenize(c.Content)
			score := 0.0
			for tok := range queryTokens {
				if chunkTokens[tok] {
					score += idf(tok)
				}
			}
			keywordScored = append(keywordScored, scored{c.ID, score})
		}
		sort.Slice(keywordScored, func(i, j int) bool { return keywordScored[i].score > keywordScored[j].score })
		keywordRanked := make([]string, len(keywordScored))
		for i, s := range keywordScored {
			keywordRanked[i] = s.id
		}

		// Hybrid ranking (RRF via the production hybrid package)
		byID := make(map[string]candidate)
		for _, c := range tc.Chunks {
			byID[c.ID] = candidate{c.ID}
		}
		toCandidates := func(ids []string) []candidate {
			out := make([]candidate, len(ids))
			for i, id := range ids {
				out[i] = byID[id]
			}
			return out
		}
		fused := hybrid.Fuse(toCandidates(vectorRanked), toCandidates(keywordRanked), 60, len(tc.Chunks))
		hybridRanked := make([]string, len(fused))
		for i, f := range fused {
			hybridRanked[i] = f.Item.ID()
		}

		fmt.Printf("Case: %s  (relevant: %s)\n", tc.Name, strings.Join(tc.Relevant, ", "))
		for mode, ranked := range map[string][]string{
			"vector": vectorRanked, "keyword": keywordRanked, "hybrid": hybridRanked,
		} {
			r1 := recallAtK(ranked, tc.Relevant, 1)
			r3 := recallAtK(ranked, tc.Relevant, 3)
			totals[mode][1] += r1
			totals[mode][3] += r3
			fmt.Printf("  %-8s top1=%s  Recall@1=%.2f  @3=%.2f\n", mode, ranked[0], r1, r3)
		}
		fmt.Println()
	}

	fmt.Println("=== Mean Recall across cases ===")
	for _, mode := range []string{"vector", "keyword", "hybrid"} {
		fmt.Printf("  %-8s Recall@1=%.2f  Recall@3=%.2f\n", mode,
			totals[mode][1]/float64(len(golden.Cases)),
			totals[mode][3]/float64(len(golden.Cases)))
	}
}
