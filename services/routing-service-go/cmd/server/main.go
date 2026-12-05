// Command server is the Go routing-service: wildcard-subdomain sites
// served from S3/MinIO with Redis-cached slug resolution.
//
// Port of services/routing-service/src/index.ts (Express). Same external
// behaviour: <slug>.localhost:4002 / <slug>.<ip>.nip.io:4002, /site/<slug>/
// path mode, referer fallback, candidate-key resolution, SPA fallback.
package main

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"push2prod/routing-service-go/internal/resolve"
	"push2prod/routing-service-go/internal/s3store"
	"push2prod/routing-service-go/internal/server"
)

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	slog.SetDefault(logger)

	port := envOr("ROUTING_SERVICE_PORT", "4002")
	databaseURL := envOr("DATABASE_URL", "postgresql://postgres:postgres@localhost:5433/PUSH2PROD")
	redisURL := envOr("REDIS_URL", "redis://localhost:6380")
	bucket := envOr("S3_BUCKET_NAME", "push2prod-builds")

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		logger.Error("create pg pool", "error", err)
		os.Exit(1)
	}
	defer pool.Close()

	// Redis is cache-aside only — failure to connect degrades to DB reads,
	// never blocks serving. (TS version would error on every request.)
	var redisClient *redis.Client
	if opts, err := redis.ParseURL(redisURL); err == nil {
		redisClient = redis.NewClient(opts)
		defer redisClient.Close()
		pingCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		if err := redisClient.Ping(pingCtx).Err(); err != nil {
			logger.Warn("redis unavailable, serving without route cache", "error", err)
			redisClient = nil
		}
		cancel()
	} else {
		logger.Warn("invalid REDIS_URL, serving without route cache", "error", err)
	}

	store, err := s3store.New(ctx, s3store.Config{
		Region:          envOr("S3_REGION", "us-east-1"),
		Endpoint:        os.Getenv("S3_ENDPOINT"),
		AccessKeyID:     firstEnv("S3_ACCESS_KEY", "S3_ACCESS_KEY_ID"),
		SecretAccessKey: firstEnv("S3_SECRET_KEY", "S3_SECRET_ACCESS_KEY"),
		ForcePathStyle:  parseBoolEnv("S3_FORCE_PATH_STYLE"),
	})
	if err != nil {
		logger.Error("create s3 store", "error", err)
		os.Exit(1)
	}

	resolver := resolve.NewDBResolver(pool, redisClient, store, bucket, logger)
	siteServer := server.New(resolver, store, bucket, logger)

	httpServer := &http.Server{
		Addr:              ":" + port,
		Handler:           siteServer.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(shutdownCtx)
	}()

	logger.Info("routing-service (go) listening", "port", port, "bucket", bucket)
	if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		logger.Error("server failed", "error", err)
		os.Exit(1)
	}
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func firstEnv(keys ...string) string {
	for _, k := range keys {
		if v := os.Getenv(k); v != "" {
			return v
		}
	}
	return ""
}

func parseBoolEnv(key string) bool {
	v := os.Getenv(key)
	if v == "" {
		return false
	}
	b, err := strconv.ParseBool(v)
	return err == nil && b
}
