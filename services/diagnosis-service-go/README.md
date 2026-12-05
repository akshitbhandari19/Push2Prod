# Diagnosis Service (Go) — production port

TypeScript prototype (`services/diagnosis-service`) ka Go port. Same endpoints,
same JSON contracts, same algorithms — hash embeddings even cross-language
identical hain (same FNV-1a), isliye golden-set eval numbers exactly match karte hain:

| Mode | TS prototype | Go port |
|---|---|---|
| Vector-only Recall@1/@3 | 0.80 / 1.00 | 0.80 / 1.00 |
| Keyword-only Recall@1/@3 | 1.00 / 1.00 | 1.00 / 1.00 |
| Hybrid (RRF) Recall@1/@3 | 0.80 / 1.00 | 0.80 / 1.00 |

## Structure

```
cmd/server/main.go        HTTP API (net/http ServeMux, Go 1.22+ patterns) + graceful shutdown
cmd/eval/main.go          Golden-set retrieval eval (in-memory)
internal/chunk/           Log chunking + error-query extraction (pure, tested)
internal/embeddings/      Hash (offline) + OpenAI (semantic) providers, cosine, pgvector literal
internal/hybrid/          Reciprocal Rank Fusion (generic, dedupe by candidate ID)
internal/generate/        Heuristic fallback + OpenAI LLM generator (structured JSON)
internal/diagnosis/       pgx repository: ingest / hybrid retrieve / diagnose / ownership
internal/consumer/        Redis Streams consumer (diagnosis-jobs, XAUTOCLAIM recovery)
```

External deps sirf do hain: `jackc/pgx/v5` (Postgres) aur `redis/go-redis/v9`.
Baaki sab stdlib — HTTP server, OpenAI clients (plain `net/http`), UUID (crypto/rand).

## Run / Test / Eval

```bash
cd services/diagnosis-service-go
go test ./...          # unit tests (chunking, embeddings, RRF, heuristics)
go vet ./...
go run ./cmd/eval      # golden-set eval — ../diagnosis-service/scripts/golden-set.json padhta hai
DATABASE_URL=postgresql://postgres:postgres@localhost:5433/PUSH2PROD \
REDIS_URL=redis://localhost:6380 \
go run ./cmd/server    # :3003 (DIAGNOSIS_SERVICE_PORT)
```

Docker (compose mein default yahi chalta hai):

```bash
docker compose up -d diagnosis-service-go     # gateway isko point karta hai (DIAGNOSIS_SERVICE_URL)
docker compose --profile ts-prototype up -d diagnosis-service   # purana TS prototype compare karne ke liye
```

## Env (TS prototype jaisi hi)

`DATABASE_URL`, `REDIS_URL`, `DIAGNOSIS_SERVICE_PORT` (3003), `OPENAI_API_KEY`,
`OPENAI_EMBEDDING_MODEL`, `OPENAI_CHAT_MODEL`, `EMBEDDING_PROVIDER`, `DIAGNOSIS_PROVIDER`.
Key khali = offline mode (local hash embeddings + heuristic generator).
