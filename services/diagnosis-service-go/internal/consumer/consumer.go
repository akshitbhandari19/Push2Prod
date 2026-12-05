// Package consumer is the Redis Streams auto-diagnosis worker.
//
// Port of the TypeScript consumer (services/diagnosis-service/src/consumer.ts).
// Build failures are enqueued by build-controller on the "diagnosis-jobs"
// stream; this consumer group picks them up and runs the full diagnosis
// pipeline. XACK only on success — failures stay pending and XAUTOCLAIM
// reclaims them (crash recovery), exactly like the TS version.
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

	"push2prod/diagnosis-service-go/internal/diagnosis"
)

// Stream and group names are shared with build-controller / TS consumer.
const (
	Stream = "diagnosis-jobs"
	Group  = "diagnosis-service-group"
)

// Consumer runs the diagnosis job loop.
type Consumer struct {
	client *redis.Client
	svc    *diagnosis.Service
	worker string
	logger *slog.Logger
}

// NewClient parses a redis:// URL into a go-redis client.
func NewClient(url string) (*redis.Client, error) {
	opts, err := redis.ParseURL(url)
	if err != nil {
		return nil, fmt.Errorf("parse redis url: %w", err)
	}
	return redis.NewClient(opts), nil
}

// New builds a Consumer around an existing diagnosis service.
func New(client *redis.Client, svc *diagnosis.Service, logger *slog.Logger) *Consumer {
	var suffix [4]byte
	_, _ = rand.Read(suffix[:])
	return &Consumer{
		client: client,
		svc:    svc,
		worker: "diagnosis-worker-" + hex.EncodeToString(suffix[:]),
		logger: logger,
	}
}

// Ping is used by the HTTP health endpoint.
func (c *Consumer) Ping(ctx context.Context) error {
	return c.client.Ping(ctx).Err()
}

func (c *Consumer) processMessage(ctx context.Context, msg redis.XMessage) {
	rawID, ok := msg.Values["deploymentId"].(string)
	if !ok || rawID == "" {
		c.logger.Error("invalid diagnosis job payload, acking poison message", "id", msg.ID, "values", msg.Values)
		if err := c.client.XAck(ctx, Stream, Group, msg.ID).Err(); err != nil {
			c.logger.Error("xack poison message failed", "id", msg.ID, "error", err)
		}
		return
	}

	if _, err := c.svc.Diagnose(ctx, rawID, 8); err != nil {
		// No XACK: message stays pending, XAUTOCLAIM retries it later.
		c.logger.Error("diagnosis job failed (will retry via autoclaim)", "id", msg.ID, "deployment", rawID, "error", err)
		return
	}

	if err := c.client.XAck(ctx, Stream, Group, msg.ID).Err(); err != nil {
		c.logger.Error("xack failed", "id", msg.ID, "error", err)
		return
	}
	c.logger.Info("diagnosis job completed", "id", msg.ID, "deployment", rawID)
}

// Run blocks until ctx is cancelled or a fatal setup error occurs.
func (c *Consumer) Run(ctx context.Context) error {
	if err := c.client.Ping(ctx).Err(); err != nil {
		return fmt.Errorf("redis ping: %w", err)
	}
	c.logger.Info("diagnosis consumer connected to redis", "worker", c.worker)

	err := c.client.XGroupCreateMkStream(ctx, Stream, Group, "0").Err()
	if err != nil && !strings.Contains(err.Error(), "BUSYGROUP") {
		return fmt.Errorf("create consumer group: %w", err)
	}
	c.logger.Info("listening for diagnosis jobs", "worker", c.worker, "stream", Stream)

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		result, err := c.client.XReadGroup(ctx, &redis.XReadGroupArgs{
			Group:    Group,
			Consumer: c.worker,
			Streams:  []string{Stream, ">"},
			Count:    1,
			Block:    5 * time.Second,
		}).Result()
		if err != nil {
			if errors.Is(err, redis.Nil) {
				// No new messages within block window — fall through to autoclaim.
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
				c.processMessage(ctx, msg)
			}
		}

		// Crash recovery: reclaim pending jobs idle for 60s+.
		claimedMessages, _, claimErr := c.client.XAutoClaim(ctx, &redis.XAutoClaimArgs{
			Stream:   Stream,
			Group:    Group,
			Consumer: c.worker,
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
		for _, msg := range claimedMessages {
			c.logger.Warn("auto-claimed pending diagnosis job", "id", msg.ID)
			c.processMessage(ctx, msg)
		}
	}
}
