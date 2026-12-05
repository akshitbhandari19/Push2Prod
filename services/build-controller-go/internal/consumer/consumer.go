// Package consumer is the Redis Streams consumer loop for build jobs.
//
// Port of services/build-controller/src/index.ts: consumer group
// "build-controller-group" on stream "build-events", XREADGROUP BLOCK 5s,
// XAUTOCLAIM crash recovery for pending jobs idle 60s+.
package consumer

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"push2prod/build-controller-go/internal/worker"
)

// Consumer runs the build-job loop.
type Consumer struct {
	client   *redis.Client
	worker   *worker.Worker
	workerID string
	logger   *slog.Logger
}

// New builds the consumer around a worker.
func New(client *redis.Client, w *worker.Worker, logger *slog.Logger) *Consumer {
	if logger == nil {
		logger = slog.Default()
	}
	var suffix [4]byte
	_, _ = rand.Read(suffix[:])
	return &Consumer{
		client:   client,
		worker:   w,
		workerID: "worker-" + hex.EncodeToString(suffix[:]),
		logger:   logger,
	}
}

// RedisAcker adapts go-redis to worker.Acker.
type RedisAcker struct{ Client *redis.Client }

// XAck acknowledges one stream message.
func (a RedisAcker) XAck(ctx context.Context, stream, group, id string) error {
	return a.Client.XAck(ctx, stream, group, id).Err()
}

// RedisDiagnoser enqueues diagnosis jobs (worker.Diagnoser).
type RedisDiagnoser struct{ Client *redis.Client }

// EnqueueDiagnosis XADDs one diagnosis job (best effort at call sites).
func (d RedisDiagnoser) EnqueueDiagnosis(ctx context.Context, deploymentID string) error {
	return d.Client.XAdd(ctx, &redis.XAddArgs{
		Stream: worker.DiagnosisStream,
		Values: map[string]any{"deploymentId": deploymentID},
	}).Err()
}

func payloadFromValues(values map[string]any) worker.Payload {
	str := func(key string) string {
		if v, ok := values[key].(string); ok {
			return v
		}
		return ""
	}
	return worker.Payload{
		DeploymentID:  str("deploymentId"),
		RepositoryURL: str("repositoryUrl"),
		Branch:        str("branch"),
		BuildCommand:  str("buildCommand"),
		OutputDir:     str("outputDir"),
		RootDir:       str("rootDir"),
	}
}

// Run blocks until ctx is cancelled or setup fails fatally.
func (c *Consumer) Run(ctx context.Context) error {
	if err := c.client.Ping(ctx).Err(); err != nil {
		return fmt.Errorf("redis ping: %w", err)
	}
	c.logger.Info("connected to Redis", "worker", c.workerID)

	err := c.client.XGroupCreateMkStream(ctx, worker.StreamName, worker.GroupName, "0").Err()
	if err != nil && !strings.Contains(err.Error(), "BUSYGROUP") {
		return fmt.Errorf("create consumer group: %w", err)
	}
	c.logger.Info("listening for build jobs", "worker", c.workerID, "stream", worker.StreamName)

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		result, err := c.client.XReadGroup(ctx, &redis.XReadGroupArgs{
			Group:    worker.GroupName,
			Consumer: c.workerID,
			Streams:  []string{worker.StreamName, ">"},
			Count:    1,
			Block:    5 * time.Second,
		}).Result()
		if err != nil {
			if errors.Is(err, redis.Nil) {
				// No message in window — fall through to autoclaim.
			} else if ctx.Err() != nil {
				return ctx.Err()
			} else {
				c.logger.Error("xreadgroup failed", "error", err)
				time.Sleep(2 * time.Second)
				continue
			}
		}
		for _, stream := range result {
			for _, msg := range stream.Messages {
				c.logger.Info("received build job", "message", msg.ID)
				if err := c.worker.Process(ctx, c.workerID, payloadFromValues(msg.Values), msg.ID); err != nil {
					c.logger.Error("build job processing failed (message left pending for retry)", "message", msg.ID, "error", err)
				}
			}
		}

		claimed, _, claimErr := c.client.XAutoClaim(ctx, &redis.XAutoClaimArgs{
			Stream:   worker.StreamName,
			Group:    worker.GroupName,
			Consumer: c.workerID,
			MinIdle:  60 * time.Second,
			Start:    "0-0",
			Count:    1,
		}).Result()
		if claimErr != nil {
			if !errors.Is(claimErr, redis.Nil) && ctx.Err() == nil {
				c.logger.Error("xautoclaim failed", "error", claimErr)
			}
			continue
		}
		for _, msg := range claimed {
			c.logger.Warn("auto-claimed pending build job", "message", msg.ID)
			if err := c.worker.Process(ctx, c.workerID, payloadFromValues(msg.Values), msg.ID); err != nil {
				c.logger.Error("auto-claimed build job failed", "message", msg.ID, "error", err)
			}
		}
	}
}
