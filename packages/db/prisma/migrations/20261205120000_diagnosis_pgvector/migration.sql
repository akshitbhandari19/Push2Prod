-- ============================================================================
-- Diagnosis feature: pgvector semantic search over build logs
--
-- 1. `vector` extension enable karo (pgvector image chahiye — dekho
--    docker-compose.yml: postgres image = pgvector/pgvector:pg16)
-- 2. BuildLogChunk table: embedding (vector) + tsv (generated tsvector column)
-- 3. Indexes: HNSW cosine index (semantic) + GIN index (full-text)
-- 4. DeploymentDiagnosis table: generated diagnosis store karne ke liye
-- ============================================================================

CREATE EXTENSION IF NOT EXISTS vector;

-- BuildLogChunk: failed build ke log chunks + unke embeddings
CREATE TABLE "BuildLogChunk" (
    "id" TEXT NOT NULL,
    "content" TEXT NOT NULL,
    "chunkIndex" INTEGER NOT NULL,
    "startLine" INTEGER NOT NULL,
    "endLine" INTEGER NOT NULL,
    "embedding" vector(1536),
    -- tsvector column DB khud content se generate karta hai (STORED = disk pe persist)
    "tsv" TSVECTOR GENERATED ALWAYS AS (to_tsvector('english', "content")) STORED,
    "createdAt" TIMESTAMP(3) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    "deploymentId" TEXT NOT NULL,

    CONSTRAINT "BuildLogChunk_pkey" PRIMARY KEY ("id")
);

-- DeploymentDiagnosis: har deployment ki ek generated diagnosis (re-run = upsert)
CREATE TABLE "DeploymentDiagnosis" (
    "id" TEXT NOT NULL,
    "rootCause" TEXT NOT NULL,
    "suggestedFix" TEXT NOT NULL,
    "confidence" DOUBLE PRECISION NOT NULL,
    "provider" TEXT NOT NULL,
    "evidence" JSONB NOT NULL,
    "createdAt" TIMESTAMP(3) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    "updatedAt" TIMESTAMP(3) NOT NULL,
    "deploymentId" TEXT NOT NULL,

    CONSTRAINT "DeploymentDiagnosis_pkey" PRIMARY KEY ("id")
);

-- Indexes
CREATE INDEX "BuildLogChunk_deploymentId_idx" ON "BuildLogChunk"("deploymentId");

-- HNSW index: cosine distance (<=>) pe fast approximate nearest-neighbour search
CREATE INDEX "BuildLogChunk_embedding_hnsw_idx"
    ON "BuildLogChunk" USING hnsw ("embedding" vector_cosine_ops);

-- GIN index: full-text search (ts_rank / websearch_to_tsquery) fast karne ke liye
CREATE INDEX "BuildLogChunk_tsv_gin_idx" ON "BuildLogChunk" USING gin ("tsv");

CREATE UNIQUE INDEX "DeploymentDiagnosis_deploymentId_key" ON "DeploymentDiagnosis"("deploymentId");

-- Foreign keys (cascade delete: deployment delete = chunks + diagnosis bhi delete)
ALTER TABLE "BuildLogChunk"
    ADD CONSTRAINT "BuildLogChunk_deploymentId_fkey"
    FOREIGN KEY ("deploymentId") REFERENCES "Deployment"("id") ON DELETE CASCADE ON UPDATE CASCADE;

ALTER TABLE "DeploymentDiagnosis"
    ADD CONSTRAINT "DeploymentDiagnosis_deploymentId_fkey"
    FOREIGN KEY ("deploymentId") REFERENCES "Deployment"("id") ON DELETE CASCADE ON UPDATE CASCADE;
