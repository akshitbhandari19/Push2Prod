// Package store is the Postgres repository for the build-controller.
//
// Port of the Prisma calls in worker.ts/build.ts/k8s-executor.ts.
// BuildLog/BuildEvent inserts run in one transaction (TS did two separate
// creates — same visible result, atomic in Go).
package store

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrNotFound means the deployment row does not exist.
var ErrNotFound = errors.New("deployment not found")

// Deployment is the lease/status slice of the Deployment table the
// controller operates on.
type Deployment struct {
	ID           string
	Status       string
	AttemptCount int
	LockedBy     *string
}

// Repository persists deployment state and build logs/events.
type Repository struct {
	Pool *pgxpool.Pool
}

// New wraps a pgx pool.
func New(pool *pgxpool.Pool) *Repository { return &Repository{Pool: pool} }

func newUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(fmt.Sprintf("crypto/rand failed: %v", err))
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// GetDeployment loads status/attempt/lock fields. ErrNotFound if absent.
func (r *Repository) GetDeployment(ctx context.Context, id string) (*Deployment, error) {
	var d Deployment
	err := r.Pool.QueryRow(ctx, `
		SELECT "id", "status", "attemptCount", "lockedBy"
		FROM "Deployment" WHERE "id" = $1`, id).
		Scan(&d.ID, &d.Status, &d.AttemptCount, &d.LockedBy)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get deployment: %w", err)
	}
	return &d, nil
}

// DeploymentStatus returns only the status column (cancellation polling).
func (r *Repository) DeploymentStatus(ctx context.Context, id string) (string, error) {
	d, err := r.GetDeployment(ctx, id)
	if err != nil {
		return "", err
	}
	return d.Status, nil
}

// LockDeployment marks BUILDING, stamps the worker lease and increments
// the attempt counter (worker.ts step 4).
func (r *Repository) LockDeployment(ctx context.Context, id, workerID string, until time.Time) error {
	_, err := r.Pool.Exec(ctx, `
		UPDATE "Deployment"
		SET "status" = 'BUILDING', "lockedBy" = $1, "lockedUntil" = $2,
		    "attemptCount" = "attemptCount" + 1, "updatedAt" = now()
		WHERE "id" = $3`, workerID, until, id)
	return err
}

// SetStatus updates only the status column.
func (r *Repository) SetStatus(ctx context.Context, id, status string) error {
	_, err := r.Pool.Exec(ctx,
		`UPDATE "Deployment" SET "status" = $1, "updatedAt" = now() WHERE "id" = $2`, status, id)
	return err
}

// SetTerminalStatus updates status and clears the lease (final state).
func (r *Repository) SetTerminalStatus(ctx context.Context, id, status string) error {
	_, err := r.Pool.Exec(ctx, `
		UPDATE "Deployment"
		SET "status" = $1, "lockedBy" = NULL, "lockedUntil" = NULL, "updatedAt" = now()
		WHERE "id" = $2`, status, id)
	return err
}

// MarkMaxAttemptsExceeded mirrors the TS max-attempts update
// (status + lastError only).
func (r *Repository) MarkMaxAttemptsExceeded(ctx context.Context, id string) error {
	_, err := r.Pool.Exec(ctx, `
		UPDATE "Deployment"
		SET "status" = 'ERROR', "lastError" = 'Max retry attempts exceeded.', "updatedAt" = now()
		WHERE "id" = $1`, id)
	return err
}

// MarkRetryQueued mirrors the worker catch path: back to QUEUED with
// lastError recorded and lease cleared (message stays pending for retry).
func (r *Repository) MarkRetryQueued(ctx context.Context, id, lastError string) error {
	_, err := r.Pool.Exec(ctx, `
		UPDATE "Deployment"
		SET "status" = 'QUEUED', "lastError" = $1, "lockedBy" = NULL, "lockedUntil" = NULL, "updatedAt" = now()
		WHERE "id" = $2`, lastError, id)
	return err
}

// LogEvent writes one BuildLog row and one BuildEvent row atomically.
func (r *Repository) LogEvent(ctx context.Context, deploymentID, message, eventType string) error {
	tx, err := r.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after Commit

	if _, err := tx.Exec(ctx,
		`INSERT INTO "BuildLog" ("id", "message", "deploymentId") VALUES ($1, $2, $3)`,
		newUUID(), message, deploymentID); err != nil {
		return fmt.Errorf("insert build log: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO "BuildEvent" ("id", "type", "message", "deploymentId") VALUES ($1, $2, $3, $4)`,
		newUUID(), eventType, message, deploymentID); err != nil {
		return fmt.Errorf("insert build event: %w", err)
	}
	return tx.Commit(ctx)
}

// ProjectEnvVars returns the project's env vars in TS wire format
// "KEY1=VAL1,KEY2=VAL2" (empty string when none).
func (r *Repository) ProjectEnvVars(ctx context.Context, deploymentID string) (string, error) {
	rows, err := r.Pool.Query(ctx, `
		SELECT ev."key", ev."value"
		FROM "ProjectEnvVar" ev
		JOIN "Project" p ON p."id" = ev."projectId"
		JOIN "Deployment" d ON d."projectId" = p."id"
		WHERE d."id" = $1
		ORDER BY ev."createdAt" ASC`, deploymentID)
	if err != nil {
		return "", err
	}
	defer rows.Close()

	var parts []string
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return "", err
		}
		parts = append(parts, k+"="+v)
	}
	return strings.Join(parts, ","), rows.Err()
}
