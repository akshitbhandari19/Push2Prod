# Build Controller (Go) — production port

TypeScript build-controller (`services/build-controller/src/`) ka Go port.
Same stream/group names, same DB writes, same spawn configuration — sirf
single static binary (no Node runtime, no Prisma).

## Kaam kya karta hai

1. **Consume**: Redis Stream `build-events` (group `build-controller-group`)
   se jobs uthata hai — XREADGROUP BLOCK 5s + XAUTOCLAIM crash recovery.
2. **Lease**: deployment ko lock karta hai (`lockedBy`/`lockedUntil` +10m,
   `attemptCount++`). Terminal (READY/ERROR/CANCELLED) jobs idempotently ACK —
   rebuild nahi hota. 3 attempts ke baad ERROR + diagnosis enqueue.
3. **Spawn** (BUILD_MODE):
   - `docker` (default): `docker run --rm --memory 1800m --memory-swap 3500m
     --cpus 2 --cap-drop ALL` sibling container, stdout/stderr controller logs
     mein stream, har 5s DB poll karke CANCELLED pe `docker stop`.
   - `kubernetes`: batch Job (`backoffLimit 0`, 15m deadline, 1h TTL,
     `build-runner-sa`, zero-trust security contexts, resources
     1500Mi/2000m limits) — credentials `push2prod-secrets` Secret se,
     cancellation pe Job delete (Background propagation).
4. **Finish**: terminal status + unlock, failure par `diagnosis-jobs` stream
   mein auto-diagnosis job (best-effort), phir XACK.

Runner container khud clone/install/build/S3-upload/READY-update karta hai
(`services/build-runner` TS hi rehta hai — uski language user builds ke liye
irrelevant hai). TS controller ki `s3.ts` dead code thi (kahin import nahi)
isliye port nahi hui.

## Structure

```
cmd/controller/main.go       wiring: pool, redis, executor by BUILD_MODE, consumer loop
internal/config/             env config (TS-identical defaults)
internal/store/              pgx repository: lease, status, log events (tx), project env vars
internal/orchestrator/       performCloneAndBuild port: BUILDING → env → executor → events
internal/executor/           DockerArgs + BuildJobManifest (pure builders) …
internal/executor/executor.go  docker CLI runner (streaming + cancel poll)
internal/executor/k8s.go       K8s Job executor (create/poll/logs/cancel)
internal/worker/             lease/idempotency/max-attempts/diagnosis logic (+ fake-based tests)
internal/consumer/           Redis loop + XAdd diagnosis enqueuer
```

> Note: orchestration package ka naam `orchestrator` hai, `build` nahi —
> repo ki `.gitignore` mein `build/` rule hai jo Go source directory ko bhi
> ignore kar deta tha (ek commit isiliye adhura gaya tha, fix alag commit mein hai).

## Run / Test

```bash
cd services/build-controller-go
go test ./...    # docker-args parity, Job manifest, worker lease logic (fakes)
go vet ./...
DATABASE_URL=postgresql://postgres:postgres@localhost:5433/PUSH2PROD \
REDIS_URL=redis://localhost:6380 BUILD_MODE=docker \
go run ./cmd/controller
```

Docker compose mein default yahi chalta hai (`/var/run/docker.sock` mount ke saath).
TS version chahiye toh: `docker compose --profile ts-prototype up -d build-controller`
