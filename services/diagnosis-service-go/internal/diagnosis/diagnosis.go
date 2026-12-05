// Package diagnosis orchestrates ingestion, hybrid retrieval and generation
// against PostgreSQL (pgvector). Port of the TypeScript prototype
// (services/diagnosis-service/src/lib/{store,retrieve,diagnose}.ts).
//
// Prisma modelled the tables, but vector/tsvector columns are written and
// read with raw SQL — the Go port uses pgx with the same raw queries.
package diagnosis

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"push2prod/diagnosis-service-go/internal/chunk"
	"push2prod/diagnosis-service-go/internal/embeddings"
	"push2prod/diagnosis-service-go/internal/generate"
	"push2prod/diagnosis-service-go/internal/hybrid"
)

// Sentinel errors so HTTP handlers can map failures to status codes
// (mirrors the TS prototype's message-matching behaviour, but typed).
var (
	ErrDeploymentNotFound = errors.New("deployment not found")
	ErrNoLogs             = errors.New("no build logs for deployment")
	ErrNoEvidence         = errors.New("no relevant log chunks retrieved")
	ErrNoDiagnosis        = errors.New("no diagnosis generated yet")
)

// Service bundles the DB pool and the two AI providers.
type Service struct {
	Pool       *pgxpool.Pool
	Embeddings embeddings.Provider
	Generator  generate.Generator
}

// Record is the persisted diagnosis (JSON shape matches the TS contract).
type Record struct {
	ID           string              `json:"id"`
	DeploymentID string              `json:"deploymentId"`
	RootCause    string              `json:"rootCause"`
	SuggestedFix string              `json:"suggestedFix"`
	Confidence   float64             `json:"confidence"`
	Provider     string              `json:"provider"`
	Evidence     []generate.Evidence `json:"evidence"`
	CreatedAt    string              `json:"createdAt"`
	UpdatedAt    string              `json:"updatedAt"`
}

// chunkRow is a retrieved BuildLogChunk row; ID() satisfies hybrid.Candidate.
type chunkRow struct {
	id         string
	content    string
	chunkIndex int
	startLine  int
	endLine    int
}

func (c chunkRow) ID() string { return c.id }

func (c chunkRow) toEvidence(source string, score float64) generate.Evidence {
	return generate.Evidence{
		ChunkID:   c.id,
		Content:   c.content,
		StartLine: c.startLine,
		EndLine:   c.endLine,
		Source:    source,
		Score:     score,
	}
}

// LoadLogLines returns the raw log lines of a deployment in creation order.
func (s *Service) LoadLogLines(ctx context.Context, deploymentID string) ([]chunk.Line, error) {
	rows, err := s.Pool.Query(ctx,
		`SELECT "message" FROM "BuildLog" WHERE "deploymentId" = $1 ORDER BY "createdAt" ASC`,
		deploymentID)
	if err != nil {
		return nil, fmt.Errorf("query build logs: %w", err)
	}
	defer rows.Close()

	var lines []chunk.Line
	for rows.Next() {
		var msg string
		if err := rows.Scan(&msg); err != nil {
			return nil, err
		}
		lines = append(lines, chunk.Line{Message: msg})
	}
	return lines, rows.Err()
}

// HasChunks reports whether chunks for this deployment already exist.
func (s *Service) HasChunks(ctx context.Context, deploymentID string) (bool, error) {
	var count int
	err := s.Pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM "BuildLogChunk" WHERE "deploymentId" = $1`, deploymentID).Scan(&count)
	return count > 0, err
}

// IngestDeploymentLogs chunks, embeds and stores all logs of a deployment.
// Re-ingestion replaces old chunks transactionally (no half-state visible).
// Returns the number of chunks stored.
func (s *Service) IngestDeploymentLogs(ctx context.Context, deploymentID string) (int, error) {
	lines, err := s.LoadLogLines(ctx, deploymentID)
	if err != nil {
		return 0, err
	}
	chunks := chunk.ChunkLines(lines, chunk.Options{})
	if len(chunks) == 0 {
		return 0, nil
	}

	texts := make([]string, len(chunks))
	for i, c := range chunks {
		texts[i] = c.Content
	}
	vectors, err := s.Embeddings.Embed(texts)
	if err != nil {
		return 0, fmt.Errorf("embed chunks: %w", err)
	}
	if len(vectors) != len(chunks) {
		return 0, fmt.Errorf("embedding count mismatch: expected %d, got %d", len(chunks), len(vectors))
	}
	for i, v := range vectors {
		if len(v) != s.Embeddings.Dimensions() {
			return 0, fmt.Errorf(
				"embedding dimension mismatch (chunk %d): expected %d, got %d — DB column is vector(1536)",
				i, s.Embeddings.Dimensions(), len(v))
		}
	}

	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after Commit

	if _, err := tx.Exec(ctx,
		`DELETE FROM "BuildLogChunk" WHERE "deploymentId" = $1`, deploymentID); err != nil {
		return 0, fmt.Errorf("delete old chunks: %w", err)
	}
	for i, c := range chunks {
		if _, err := tx.Exec(ctx, `
			INSERT INTO "BuildLogChunk" ("id", "content", "chunkIndex", "startLine", "endLine", "embedding", "deploymentId")
			VALUES ($1, $2, $3, $4, $5, $6::vector, $7)`,
			newUUID(), c.Content, c.ChunkIndex, c.StartLine, c.EndLine,
			embeddings.ToVectorLiteral(vectors[i]), deploymentID); err != nil {
			return 0, fmt.Errorf("insert chunk %d: %w", i, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit ingestion: %w", err)
	}
	return len(chunks), nil
}

// RetrieveHybridEvidence runs both retrieval paths (vector kNN + Postgres
// FTS) scoped to the same project, then fuses them with RRF.
func (s *Service) RetrieveHybridEvidence(
	ctx context.Context,
	deploymentID, query string,
	topK int,
) ([]generate.Evidence, error) {
	if topK <= 0 {
		topK = 8
	}
	candidateK := topK * 4

	var projectID string
	err := s.Pool.QueryRow(ctx,
		`SELECT "projectId" FROM "Deployment" WHERE "id" = $1`, deploymentID).Scan(&projectID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrDeploymentNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("resolve project: %w", err)
	}

	queryVectors, err := s.Embeddings.Embed([]string{query})
	if err != nil {
		return nil, fmt.Errorf("embed query: %w", err)
	}
	vectorLiteral := embeddings.ToVectorLiteral(queryVectors[0])

	// Path 1: vector kNN (cosine distance <=> ascending = most similar first)
	vectorResults, err := s.queryChunks(ctx, `
		SELECT c."id", c."content", c."chunkIndex", c."startLine", c."endLine"
		FROM "BuildLogChunk" c
		JOIN "Deployment" d ON d."id" = c."deploymentId"
		WHERE d."projectId" = $1 AND c."embedding" IS NOT NULL
		ORDER BY c."embedding" <=> $2::vector
		LIMIT $3`, projectID, vectorLiteral, candidateK)
	if err != nil {
		return nil, fmt.Errorf("vector search: %w", err)
	}

	// Path 2: keyword / full-text (tsvector generated column)
	keywordResults, err := s.queryChunks(ctx, `
		SELECT c."id", c."content", c."chunkIndex", c."startLine", c."endLine"
		FROM "BuildLogChunk" c
		JOIN "Deployment" d ON d."id" = c."deploymentId"
		WHERE d."projectId" = $1
		  AND c."tsv" @@ websearch_to_tsquery('english', $2)
		ORDER BY ts_rank_cd(c."tsv", websearch_to_tsquery('english', $2)) DESC
		LIMIT $3`, projectID, query, candidateK)
	if err != nil {
		return nil, fmt.Errorf("keyword search: %w", err)
	}

	fused := hybrid.Fuse(vectorResults, keywordResults, 60, topK)
	evidence := make([]generate.Evidence, len(fused))
	for i, f := range fused {
		evidence[i] = f.Item.toEvidence(f.Source, f.Score)
	}
	return evidence, nil
}

func (s *Service) queryChunks(ctx context.Context, sql string, args ...any) ([]chunkRow, error) {
	rows, err := s.Pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var chunks []chunkRow
	for rows.Next() {
		var c chunkRow
		if err := rows.Scan(&c.id, &c.content, &c.chunkIndex, &c.startLine, &c.endLine); err != nil {
			return nil, err
		}
		chunks = append(chunks, c)
	}
	return chunks, rows.Err()
}

// Diagnose runs the full pipeline for one deployment and upserts the result:
// ingest (first time only) → query → hybrid retrieval → generation → persist.
func (s *Service) Diagnose(ctx context.Context, deploymentID string, topK int) (*Record, error) {
	if topK <= 0 {
		topK = 8
	}

	var exists bool
	err := s.Pool.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM "Deployment" WHERE "id" = $1)`, deploymentID).Scan(&exists)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, ErrDeploymentNotFound
	}

	hasChunks, err := s.HasChunks(ctx, deploymentID)
	if err != nil {
		return nil, err
	}
	if !hasChunks {
		stored, err := s.IngestDeploymentLogs(ctx, deploymentID)
		if err != nil {
			return nil, err
		}
		if stored == 0 {
			return nil, fmt.Errorf("%w: no build logs to diagnose", ErrNoLogs)
		}
	}

	lines, err := s.LoadLogLines(ctx, deploymentID)
	if err != nil {
		return nil, err
	}
	query := chunk.BuildDiagnosisQuery(lines)

	evidence, err := s.RetrieveHybridEvidence(ctx, deploymentID, query, topK)
	if err != nil {
		return nil, err
	}
	if len(evidence) == 0 {
		return nil, ErrNoEvidence
	}

	generated, err := s.Generator.Generate(query, evidence)
	if err != nil {
		return nil, fmt.Errorf("generation failed: %w", err)
	}

	evidenceJSON, err := json.Marshal(evidence)
	if err != nil {
		return nil, err
	}

	record, err := s.upsertDiagnosis(ctx, deploymentID, generated, evidenceJSON)
	if err != nil {
		return nil, err
	}
	return record, nil
}

func (s *Service) upsertDiagnosis(
	ctx context.Context,
	deploymentID string,
	generated generate.Diagnosis,
	evidenceJSON []byte,
) (*Record, error) {
	var record Record
	var evidenceText string
	var createdAt, updatedAt time.Time
	err := s.Pool.QueryRow(ctx, `
		INSERT INTO "DeploymentDiagnosis"
			("id", "rootCause", "suggestedFix", "confidence", "provider", "evidence", "deploymentId", "updatedAt")
		VALUES ($1, $2, $3, $4, $5, $6::jsonb, $7, now())
		ON CONFLICT ("deploymentId") DO UPDATE SET
			"rootCause" = EXCLUDED."rootCause",
			"suggestedFix" = EXCLUDED."suggestedFix",
			"confidence" = EXCLUDED."confidence",
			"provider" = EXCLUDED."provider",
			"evidence" = EXCLUDED."evidence",
			"updatedAt" = now()
		RETURNING "id", "deploymentId", "rootCause", "suggestedFix", "confidence", "provider",
		          "evidence"::text, "createdAt", "updatedAt"`,
		newUUID(), generated.RootCause, generated.SuggestedFix, generated.Confidence,
		s.Generator.Name(), string(evidenceJSON), deploymentID,
	).Scan(
		&record.ID, &record.DeploymentID, &record.RootCause, &record.SuggestedFix,
		&record.Confidence, &record.Provider, &evidenceText, &createdAt, &updatedAt,
	)
	if err != nil {
		return nil, fmt.Errorf("upsert diagnosis: %w", err)
	}
	record.Evidence = decodeEvidence(evidenceText)
	record.CreatedAt = createdAt.Format(time.RFC3339)
	record.UpdatedAt = updatedAt.Format(time.RFC3339)
	return &record, nil
}

// GetDiagnosis returns the saved diagnosis of a deployment.
func (s *Service) GetDiagnosis(ctx context.Context, deploymentID string) (*Record, error) {
	var record Record
	var evidenceText string
	var createdAt, updatedAt time.Time
	err := s.Pool.QueryRow(ctx, `
		SELECT "id", "deploymentId", "rootCause", "suggestedFix", "confidence", "provider",
		       "evidence"::text, "createdAt", "updatedAt"
		FROM "DeploymentDiagnosis" WHERE "deploymentId" = $1`, deploymentID,
	).Scan(
		&record.ID, &record.DeploymentID, &record.RootCause, &record.SuggestedFix,
		&record.Confidence, &record.Provider, &evidenceText, &createdAt, &updatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNoDiagnosis
	}
	if err != nil {
		return nil, err
	}
	record.Evidence = decodeEvidence(evidenceText)
	record.CreatedAt = createdAt.Format(time.RFC3339)
	record.UpdatedAt = updatedAt.Format(time.RFC3339)
	return &record, nil
}

func decodeEvidence(text string) []generate.Evidence {
	var evidence []generate.Evidence
	_ = json.Unmarshal([]byte(text), &evidence)
	if evidence == nil {
		evidence = []generate.Evidence{}
	}
	return evidence
}

// AssertOwnership checks deployment.project.userId == userID (gateway injects x-user-id).
func (s *Service) AssertOwnership(ctx context.Context, deploymentID, userID string) (bool, error) {
	var owned bool
	err := s.Pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM "Deployment" d
			JOIN "Project" p ON p."id" = d."projectId"
			WHERE d."id" = $1 AND p."userId" = $2
		)`, deploymentID, userID).Scan(&owned)
	return owned, err
}
