// Package resolve maps a project slug to its S3 serve root
// ({artifactPrefix, serveDir}) using Redis cache-aside over Postgres.
//
// Port of resolveSlugToServeRoot + detectServeDirFromS3 from the TS
// routing-service. Legacy deployments built before serveDir auto-detection
// existed get fixed up once: scan S3 for index.html, persist, cache 60s.
package resolve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"push2prod/routing-service-go/internal/keys"
	"push2prod/routing-service-go/internal/s3store"
)

// ServeRoot is the cached resolution result for a slug.
type ServeRoot struct {
	Prefix   string `json:"prefix"`
	ServeDir string `json:"serveDir"`
}

// Resolver abstracts slug resolution for handler tests.
type Resolver interface {
	Resolve(ctx context.Context, slug string) (*ServeRoot, error)
}

// DBResolver resolves slugs via Redis cache → Postgres → (legacy) S3 scan.
// A nil redis client disables caching instead of failing resolution.
type DBResolver struct {
	pool     *pgxpool.Pool
	redis    *redis.Client
	store    s3store.Store
	bucket   string
	logger   *slog.Logger
	cacheTTL time.Duration
}

// NewDBResolver builds the resolver. cacheTTL <= 0 defaults to 60s.
func NewDBResolver(pool *pgxpool.Pool, redisClient *redis.Client, store s3store.Store, bucket string, logger *slog.Logger) *DBResolver {
	if logger == nil {
		logger = slog.Default()
	}
	return &DBResolver{
		pool:     pool,
		redis:    redisClient,
		store:    store,
		bucket:   bucket,
		logger:   logger,
		cacheTTL: 60 * time.Second,
	}
}

// Resolve returns the serve root for slug, or nil (no error) when the
// project/development has no READY deployment yet.
func (r *DBResolver) Resolve(ctx context.Context, slug string) (*ServeRoot, error) {
	cacheKey := "route:" + slug

	// 1. Redis cache-aside
	if r.redis != nil {
		if cached, err := r.redis.Get(ctx, cacheKey).Result(); err == nil && cached != "" {
			var root ServeRoot
			if err := json.Unmarshal([]byte(cached), &root); err == nil {
				return &root, nil
			}
			// Corrupt cache entry — fall through and overwrite below.
		}
	}

	// 2. Latest READY deployment with artifacts
	var deploymentID, prefix string
	var serveDir *string
	err := r.pool.QueryRow(ctx, `
		SELECT d."id", d."artifactPrefix", d."serveDir"
		FROM "Deployment" d
		JOIN "Project" p ON p."id" = d."projectId"
		WHERE p."slug" = $1
		  AND d."status" = 'READY'
		  AND d."artifactPrefix" IS NOT NULL
		ORDER BY d."createdAt" DESC
		LIMIT 1`, slug).Scan(&deploymentID, &prefix, &serveDir)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("resolve slug %q: %w", slug, err)
	}

	// 3. Legacy deployments have NULL serveDir — detect once and persist.
	resolvedServeDir := ""
	if serveDir != nil {
		resolvedServeDir = *serveDir
	} else {
		resolvedServeDir = r.detectServeDir(ctx, prefix)
		if _, err := r.pool.Exec(ctx,
			`UPDATE "Deployment" SET "serveDir" = $1 WHERE "id" = $2`,
			resolvedServeDir, deploymentID); err != nil {
			r.logger.Warn("persist detected serveDir failed (non-critical)", "deployment", deploymentID, "error", err)
		}
	}

	root := &ServeRoot{Prefix: prefix, ServeDir: resolvedServeDir}

	// 4. Cache for 60s
	if r.redis != nil {
		if data, err := json.Marshal(root); err == nil {
			if err := r.redis.Set(ctx, cacheKey, data, r.cacheTTL).Err(); err != nil {
				r.logger.Warn("route cache set failed (non-critical)", "slug", slug, "error", err)
			}
		}
	}
	return root, nil
}

// detectServeDir scans S3 for the shortest index.html under prefix.
func (r *DBResolver) detectServeDir(ctx context.Context, prefix string) string {
	allKeys, err := r.store.ListKeys(ctx, r.bucket, prefix+"/")
	if err != nil {
		r.logger.Error("detect serve dir from S3 failed", "prefix", prefix, "error", err)
		return ""
	}

	var htmlFiles []string
	for _, k := range allKeys {
		if strings.HasSuffix(k, "index.html") {
			htmlFiles = append(htmlFiles, k)
		}
	}
	if len(htmlFiles) == 0 {
		return ""
	}
	// Prefer shortest path (public/index.html over public/admin/index.html)
	sort.Slice(htmlFiles, func(i, j int) bool { return len(htmlFiles[i]) < len(htmlFiles[j]) })
	return keys.ServeDirFromIndexKey(prefix, htmlFiles[0])
}
