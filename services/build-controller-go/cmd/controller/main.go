// Command controller is the Go build-controller: it consumes build jobs
// from Redis Streams and spawns ephemeral build-runner containers via
// Docker CLI (default, docker.sock sibling pattern) or Kubernetes Jobs
// (BUILD_MODE=kubernetes).
//
// Port of services/build-controller/src/{index,worker,build,k8s-executor}.ts.
package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"push2prod/build-controller-go/internal/config"
	"push2prod/build-controller-go/internal/consumer"
	"push2prod/build-controller-go/internal/executor"
	"push2prod/build-controller-go/internal/orchestrator"
	"push2prod/build-controller-go/internal/store"
	"push2prod/build-controller-go/internal/worker"
)

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	slog.SetDefault(logger)

	cfg := config.FromEnv()
	logger.Info("build-controller starting", "mode", cfg.BuildMode, "runnerImage", cfg.RunnerImage)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	pool, err := pgxpool.New(ctx, cfg.DatabaseURL)
	if err != nil {
		logger.Error("create pg pool", "error", err)
		os.Exit(1)
	}
	defer pool.Close()
	repo := store.New(pool)

	redisURL := cfg.RedisURL
	if cfg.RedisHostURL != "" && os.Getenv("REDIS_URL") == "" {
		redisURL = cfg.RedisHostURL
	}
	redisOpts, err := redis.ParseURL(redisURL)
	if err != nil {
		logger.Error("parse redis url", "error", err)
		os.Exit(1)
	}
	redisClient := redis.NewClient(redisOpts)
	defer redisClient.Close()

	// Executor selection mirrors build.ts BUILD_MODE detection.
	var exec executor.Executor
	if cfg.BuildMode == "kubernetes" {
		k8sExec, err := executor.NewK8sExecutor(cfg, repo, logger)
		if err != nil {
			logger.Error("create kubernetes executor", "error", err)
			os.Exit(1)
		}
		exec = k8sExec
	} else {
		exec = executor.NewDockerExecutor(cfg, repo, logger)
	}

	orchestratorInst := orchestrator.New(cfg, repo, exec, logger)
	w := &worker.Worker{
		Repo:      repo,
		Runner:    orchestratorInst,
		Acker:     consumer.RedisAcker{Client: redisClient},
		Diagnoser: consumer.RedisDiagnoser{Client: redisClient},
		Logger:    logger,
	}

	if err := consumer.New(redisClient, w, logger).Run(ctx); err != nil && ctx.Err() == nil {
		logger.Error("consumer stopped", "error", err)
		os.Exit(1)
	}
	logger.Info("build-controller shut down")
}
