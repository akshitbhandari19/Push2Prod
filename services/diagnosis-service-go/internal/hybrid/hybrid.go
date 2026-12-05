// Package hybrid fuses vector-search and keyword-search rankings using
// Reciprocal Rank Fusion (RRF).
//
// Port of the TypeScript prototype (services/diagnosis-service/src/lib/hybrid.ts).
//
// Cosine scores and ts_rank scores live on incomparable scales, so RRF
// fuses by rank instead of score:
//
//	RRF_score(doc) = Σ 1 / (k + rank_within_path(doc))
package hybrid

import "sort"

// Candidate is anything with a stable identity for dedupe. ChunkCandidate
// (retrieval row) satisfies it via ID().
type Candidate interface {
	ID() string
}

// Fused pairs an item with its RRF score and the path(s) it came from.
type Fused[T Candidate] struct {
	Item   T
	Score  float64
	Source string // "vector" | "keyword" | "hybrid"
}

// Fuse merges two ranked lists (best first) into one RRF-ranked list.
// k is the standard RRF damping constant (60). limit caps the result size.
func Fuse[T Candidate](vectorResults, keywordResults []T, k int, limit int) []Fused[T] {
	if k <= 0 {
		k = 60
	}
	if limit <= 0 {
		limit = 8
	}

	type entry struct {
		item      T
		score     float64
		inVector  bool
		inKeyword bool
	}
	merged := make(map[string]*entry)

	addList := func(list []T, isVector bool) {
		for i, item := range list {
			rank := i + 1 // ranks are 1-based
			e, ok := merged[item.ID()]
			if !ok {
				e = &entry{item: item}
				merged[item.ID()] = e
			}
			e.score += 1.0 / float64(k+rank)
			if isVector {
				e.inVector = true
			} else {
				e.inKeyword = true
			}
		}
	}
	addList(vectorResults, true)
	addList(keywordResults, false)

	fused := make([]Fused[T], 0, len(merged))
	for _, e := range merged {
		source := "keyword"
		if e.inVector && e.inKeyword {
			source = "hybrid"
		} else if e.inVector {
			source = "vector"
		}
		fused = append(fused, Fused[T]{Item: e.item, Score: e.score, Source: source})
	}

	// Deterministic ordering: score desc, then candidate ID asc as tie-break.
	// (Go map iteration order is randomized — without a tie-break, equal RRF
	// scores would flip order between runs, making retrieval flaky.)
	sort.SliceStable(fused, func(i, j int) bool {
		if fused[i].Score != fused[j].Score {
			return fused[i].Score > fused[j].Score
		}
		return fused[i].Item.ID() < fused[j].Item.ID()
	})
	if len(fused) > limit {
		fused = fused[:limit]
	}
	return fused
}
