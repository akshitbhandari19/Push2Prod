# Routing Service (Go) — production port

TypeScript routing-service (`services/routing-service/src/index.ts`) ka Go port.
Same behaviour, same candidate-key order, same error strings:

- **Subdomain mode**: `<slug>.localhost:4002`, `<slug>.<ip>.nip.io:4002` →
  slug = first host label; direct `/site/<slug>/…` visit 301 se clean URL pe redirect.
- **Path mode**: `/site/<slug>/…` serve; bare `/site/<slug>` 301 → `/site/<slug>/`.
- **Referer fallback**: raw-IP `_next/static/...` asset hits, Referer mein
  `/site/<slug>` ho toh usi slug se serve (legacy root-relative asset URLs).
- **Resolution**: Redis cache-aside (`route:<slug>`, TTL 60s) → Postgres latest
  READY deployment → legacy `serveDir NULL` ho toh S3 scan karke detect + persist.
- **Serving**: candidate S3 keys priority order mein (serveDir → prefix →
  `server/app|pages` → `_next/` remap → `public/`), extensionless clean URLs
  (`about` → `about.html`, `about/index.html`), phir SPA index fallback.
  Extension wali missing file seedha 404 — SPA fallback nahi.

## Structure

```
cmd/server/main.go          wiring: pgx pool, optional Redis, AWS/MinIO S3 store, graceful shutdown
internal/keys/              pure candidate-key logic (port of getCandidateS3Keys) + tests
internal/resolve/           slug → {prefix, serveDir}: Redis cache, DB query, legacy S3 detection
internal/s3store/           Store interface + AWS SDK v2 impl (path-style/custom endpoint for MinIO)
internal/server/            HTTP handler: host/path/referer routing, streaming serve, MIME map
```

Redis optional hai Go version mein — connection fail ho toh bina cache DB se resolve
karta hai instead of har request pe error dena (TS version is case mein fail hoti thi).

## Run / Test

```bash
cd services/routing-service-go
go test ./...     # keys logic + handler tests (in-memory fake S3/resolver)
go vet ./...
DATABASE_URL=postgresql://postgres:postgres@localhost:5433/PUSH2PROD \
REDIS_URL=redis://localhost:6380 \
S3_ENDPOINT=http://localhost:9000 S3_FORCE_PATH_STYLE=true \
S3_ACCESS_KEY=minioadmin S3_SECRET_KEY=minioadmin S3_BUCKET_NAME=PUSH2PROD-builds \
go run ./cmd/server    # :4002 (ROUTING_SERVICE_PORT)
```

Docker compose mein default yahi chalta hai (port 4002). TS version compare karne ke liye:

```bash
docker compose --profile ts-prototype up -d routing-service
```
