# Diagnosis Service — Semantic Build-Failure Diagnosis

Failed builds ke logs pe **hybrid retrieval** (pgvector vector search + Postgres full-text)
chalakar LLM/heuristic se grounded diagnosis deta hai. Retrieval aur generation do alag
stages hain — dono independently evaluate hote hain.

## Pipeline

```
BuildLog rows → chunk (cleaned, grouped, overlap) → embed → pgvector (vector(1536) + tsvector)
                                                                      │
Query (error-lines summary) → vector kNN (<=>) ──┐                      │
                              → FTS (websearch_to_tsquery, ts_rank_cd) ─┤→ RRF fusion → top-k evidence
                                                                      │
Evidence → generator (OpenAI LLM, ya offline heuristic fallback) → DeploymentDiagnosis (DB)
```

- **Ingestion**: `src/lib/store.ts` — chunks embed karke `BuildLogChunk` table mein store.
  HNSW cosine index (semantic) + GIN index (full-text) migration `20261205120000_diagnosis_pgvector` mein.
- **Retrieval**: `src/lib/retrieve.ts` — same project ke chunks scope hote hain (isolation),
  dono paths ke ranks `src/lib/hybrid.ts` (Reciprocal Rank Fusion, k=60) se fuse hote hain.
  RRF isliye kyunki cosine scores aur `ts_rank` scores incomparable scales pe hote hain.
- **Generation**: `src/lib/generate.ts` — evidence chunks numbered context banake LLM ko
  bhejte hain; response strict JSON (`rootCause`, `suggestedFix`, `confidence`) hota hai.
  Evidence ke bahar invent karna prompt mein explicitly mana hai, aur UI mein citations dikhte hain.
- **Auto-trigger**: build fail → build-controller `diagnosis-jobs` Redis stream mein XADD →
  `src/consumer.ts` consume karke auto-diagnose karta hai (XAUTOCLAIM crash recovery ke saath).

## Providers (env-driven, no code change)

| Env | Default | Effect |
|---|---|---|
| `OPENAI_API_KEY` | _(empty)_ | Set = real semantic embeddings + LLM diagnosis. Empty = offline mode |
| `OPENAI_EMBEDDING_MODEL` | `text-embedding-3-small` | Embedding model (1536 dims — DB column fixed hai) |
| `OPENAI_CHAT_MODEL` | `gpt-4o-mini` | Diagnosis generation model |
| `EMBEDDING_PROVIDER` | `auto` | `hash` force offline; `openai` force API |
| `DIAGNOSIS_PROVIDER` | `auto` | `heuristic` force rule-based generator |

Offline mode mein embeddings deterministic feature-hashing (`local-hash`, lexical — semantic nahi)
aur generator rule-based heuristics (OOM 137, Cannot find module, ENOENT, …) hote hain.
Isse bina API key poora pipeline demo/eval ho sakta hai; real semantic quality ke liye OpenAI key chahiye.

## API

Gateway pe mount: `/api/diagnosis/*` (auth: gateway session → `x-user-id` header, ownership-checked).

| Endpoint | Kaam |
|---|---|
| `POST /diagnosis/deployments/:id/diagnose` `{topK?}` | Diagnosis generate karo (ingest + retrieve + generate + save) |
| `GET /diagnosis/deployments/:id` | Saved diagnosis lao (404 agar abhi nahi bani) |
| `POST /diagnosis/deployments/:id/ingest` | Sirf chunks ingest karo (debug/eval) |
| `GET /health` | DB + pgvector extension status, active providers |

## Run / Test / Eval

```bash
pnpm --filter @push2prod/diagnosis-service build
pnpm --filter @push2prod/diagnosis-service test        # unit tests (chunking, embeddings, RRF, heuristics)
node services/diagnosis-service/scripts/eval-retrieval.mjs   # golden-set retrieval eval (Recall@1/@3)
docker compose up -d postgres redis diagnosis-service # poora stack (pgvector image)
```

Local DB ke liye postgres image `pgvector/pgvector:pg16` hai (plain `postgres:15-alpine` mein
vector extension nahi hota). Migration apply: `pnpm --filter @push2prod/db run prisma:migrate`.

## Known limitations (honest list)

- Offline hash embeddings lexical hain — paraphrased queries pe semantic match nahi denge.
  Real semantic retrieval ke liye `OPENAI_API_KEY` set karo.
- Golden set synthetic hai (5 cases, hand-written). Real-world eval ke liye asal failed-build
  logs se golden set banao aur wahi script chalao — Recall@k numbers tabhi meaningful honge.
- Embedding model/dimension badalna = saare chunks re-embed + migration (`vector(1536)` fixed hai).
- Chunks same-project scope mein search hote hain — cross-project patterns intentionally nahi milte (privacy).
