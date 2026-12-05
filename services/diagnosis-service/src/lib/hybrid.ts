// ============================================================
// hybrid.ts — Hybrid retrieval ka fusion logic (Reciprocal Rank Fusion)
//
// Problem: vector search semantic similarity deta hai, keyword search exact
// matches (error codes, identifiers) deta hai. Dono ke scores different
// scales pe hote hain (cosine -1..1 vs ts_rank 0..∞) — seedha add karna galat hai.
//
// Solution: Reciprocal Rank Fusion (RRF) — sirf *rank* use karo, score nahi.
//   RRF_score(doc) = Σ  1 / (k + rank_within_path(doc))
//
// Ye function pure hai: DB queries (pgvector kNN + Postgres FTS) apne-apne
// ranked lists dengi, fusion yahan hoga. Eval script bhi isi function ko
// in-memory corpus pe chala ke vector-only vs keyword-only vs hybrid compare
// karegi — retrieval evaluation ka core yahi hai.
// ============================================================

/** Ek ranked list ka item — kam se kam id hona chahiye dedup ke liye. */
export interface RankedCandidate {
  id: string;
}

export interface FusedCandidate<T extends RankedCandidate> {
  item: T;
  /** RRF fused score (zyada = zyada relevant). */
  score: number;
  /** Kis path(s) mein mila — "vector" | "keyword" | "hybrid" (dono mein). */
  source: 'vector' | 'keyword' | 'hybrid';
}

/**
 * Do ranked lists (vector results, keyword results) ko RRF se fuse karo.
 *
 * @param vectorResults  semantic similarity order mein (best pehle)
 * @param keywordResults full-text rank order mein (best pehle)
 * @param k              RRF damping constant (standard value 60)
 * @param limit          kitne top results return karne hain
 */
export function fuseHybridResults<T extends RankedCandidate>(
  vectorResults: T[],
  keywordResults: T[],
  options: { k?: number; limit?: number; vectorLabel?: string; keywordLabel?: string } = {},
): FusedCandidate<T>[] {
  const k = options.k ?? 60;
  const limit = options.limit ?? 8;

  const fused = new Map<
    string,
    { item: T; score: number; inVector: boolean; inKeyword: boolean }
  >();

  const addList = (list: T[], path: 'vector' | 'keyword') => {
    list.forEach((item, index) => {
      const rank = index + 1; // ranks 1-based hote hain
      const entry = fused.get(item.id) ?? {
        item,
        score: 0,
        inVector: false,
        inKeyword: false,
      };
      entry.score += 1 / (k + rank);
      if (path === 'vector') entry.inVector = true;
      else entry.inKeyword = true;
      fused.set(item.id, entry);
    });
  };

  addList(vectorResults, 'vector');
  addList(keywordResults, 'keyword');

  return [...fused.values()]
    .sort((a, b) => b.score - a.score)
    .slice(0, limit)
    .map((entry) => ({
      item: entry.item,
      score: entry.score,
      source: (entry.inVector && entry.inKeyword
        ? 'hybrid'
        : entry.inVector
          ? 'vector'
          : 'keyword') as FusedCandidate<T>['source'],
    }));
}
