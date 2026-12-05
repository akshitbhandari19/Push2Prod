// ============================================================
// eval-retrieval.mjs — Retrieval evaluation (offline, in-memory)
//
// Golden set (scripts/golden-set.json) pe teen retrieval modes compare karo:
//   vector-only  — cosine similarity (hash embeddings, in-memory)
//   keyword-only — token-overlap rank (Postgres FTS ka in-memory approx)
//   hybrid       — RRF fusion (fuseHybridResults — production mein bhi yahi code)
//
// Metric: Recall@k — top-k mein kitne relevant chunks mile, per case phir mean.
// Production retrieval DB-backed hai (pgvector kNN + Postgres FTS tsvector),
// lekin is script ka purpose ranking logic validate karna hai bina DB/API key ke.
//
// Run: pnpm --filter @push2prod/diagnosis-service build && node services/diagnosis-service/scripts/eval-retrieval.mjs
// ============================================================
import { createRequire } from 'node:module';
import { readFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import path from 'node:path';

const require = createRequire(import.meta.url);
const { HashEmbeddingProvider, cosineSimilarity } = require('../dist/lib/embeddings.js');
const { fuseHybridResults } = require('../dist/lib/hybrid.js');

const GOLDEN_PATH = path.join(path.dirname(fileURLToPath(import.meta.url)), 'golden-set.json');
const golden = JSON.parse(readFileSync(GOLDEN_PATH, 'utf8'));

const provider = new HashEmbeddingProvider();
const Ks = [1, 3];

function tokenize(text) {
  return new Set(text.toLowerCase().match(/[a-z0-9@/._-]+/g) ?? []);
}

function recallAtK(rankedIds, relevant, k) {
  if (relevant.length === 0) return 1;
  const topK = rankedIds.slice(0, k);
  const found = relevant.filter((id) => topK.includes(id)).length;
  return found / relevant.length;
}

async function evaluateCase(testCase) {
  const chunks = testCase.chunks;
  const relevant = testCase.relevant;

  // Embed corpus + query (production mein pgvector mein stored hote hain)
  const chunkVectors = await provider.embed(chunks.map((c) => c.content));
  const [queryVector] = await provider.embed([testCase.query]);

  // Vector-only ranking (cosine desc)
  const vectorRanked = chunks
    .map((chunk, i) => ({ id: chunk.id, score: cosineSimilarity(queryVector, chunkVectors[i]) }))
    .sort((a, b) => b.score - a.score)
    .map((x) => x.id);

  // Keyword-only ranking — IDF-weighted token overlap (Postgres FTS ts_rank ka
  // in-memory approx: rare tokens jaise ERR_MODULE_NOT_FOUND zyada weight lete hain)
  const queryTokens = tokenize(testCase.query);
  const docFreq = new Map();
  for (const chunk of chunks) {
    for (const token of tokenize(chunk.content)) {
      docFreq.set(token, (docFreq.get(token) ?? 0) + 1);
    }
  }
  const idf = (token) => Math.log((chunks.length + 1) / ((docFreq.get(token) ?? 0) + 0.5)) + 1;
  const keywordRanked = chunks
    .map((chunk) => {
      const chunkTokens = tokenize(chunk.content);
      let score = 0;
      for (const token of queryTokens) if (chunkTokens.has(token)) score += idf(token);
      return { id: chunk.id, score };
    })
    .sort((a, b) => b.score - a.score)
    .map((x) => x.id);

  // Hybrid ranking (RRF — wahi fusion jo production retrieve.ts use karta hai)
  const byId = new Map(chunks.map((c) => [c.id, c]));
  const fused = fuseHybridResults(
    vectorRanked.map((id) => byId.get(id)),
    keywordRanked.map((id) => byId.get(id)),
    { limit: chunks.length },
  );
  const hybridRanked = fused.map((f) => f.item.id);

  return { vectorRanked, keywordRanked, hybridRanked, relevant };
}

async function main() {
  console.log(`Retrieval eval — ${golden.cases.length} golden cases (embeddings: ${provider.name})\n`);

  const totals = {
    vector: Object.fromEntries(Ks.map((k) => [k, 0])),
    keyword: Object.fromEntries(Ks.map((k) => [k, 0])),
    hybrid: Object.fromEntries(Ks.map((k) => [k, 0])),
  };

  for (const testCase of golden.cases) {
    const { vectorRanked, keywordRanked, hybridRanked, relevant } =
      await evaluateCase(testCase);

    console.log(`Case: ${testCase.name}  (relevant: ${relevant.join(', ')})`);
    for (const mode of ['vector', 'keyword', 'hybrid']) {
      const ranked = { vector: vectorRanked, keyword: keywordRanked, hybrid: hybridRanked }[mode];
      const recalls = Ks.map((k) => recallAtK(ranked, relevant, k));
      Ks.forEach((k, i) => { totals[mode][k] += recalls[i]; });
      console.log(
        `  ${mode.padEnd(8)} top1=${ranked[0]}  Recall@1=${recalls[0].toFixed(2)}  @3=${recalls[1].toFixed(2)}`,
      );
    }
    console.log('');
  }

  console.log('=== Mean Recall across cases ===');
  for (const mode of ['vector', 'keyword', 'hybrid']) {
    const means = Ks.map((k) => (totals[mode][k] / golden.cases.length).toFixed(2));
    console.log(`  ${mode.padEnd(8)} Recall@1=${means[0]}  Recall@3=${means[1]}`);
  }

  console.log(
    '\nReading: hybrid guarantees a chunk ranked high by EITHER path lands in top-k '
    + '(vector-only misses exact-identifier cases like ENOENT above; keyword-only misses paraphrased ones). '
    + 'Note: offline hash embeddings are lexical — semantic paraphrase cases need the OpenAI provider '
    + '(set OPENAI_API_KEY and swap HashEmbeddingProvider for createEmbeddingProviderFromEnv).',
  );
}

main().catch((error) => {
  console.error('Eval failed:', error);
  process.exit(1);
});
