// Package worker processes build jobs from the Redis stream: idempotency,
// lease locking, max-attempt handling, terminal status, diagnosis enqueue.
//
// Port of processBuildJob from services/build-controller/src/worker.ts
// (with the Stage-3 TS addition: failed builds enqueue a diagnosis job).
package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"push2prod/build-controller-go/internal/executor"
	"push2prod/build-controller-go/internal/store"
)

const maxAttempts = 3

// Stream/group names shared with the consumer and project-service producer.
const (
	StreamName      = "build-events"
	GroupName       = "build-controller-group"
	DiagnosisStream = "diagnosis-jobs"
)

// Payload is one build job (Redis stream fields, all strings).
type Payload struct {
	DeploymentID  string
	RepositoryURL string
	Branch        string
	BuildCommand  string
	OutputDir     string
	RootDir       string
}

// Repository is the slice of store.Repository the worker needs.
type Repository interface {
	GetDeployment(ctx context.Context, id string) (*store.Deployment, error)
	LockDeployment(ctx context.Context, id, workerID string, until time.Time) error
	SetTerminalStatus(ctx context.Context, id, status string) error
	MarkMaxAttemptsExceeded(ctx context.Context, id string) error
	MarkRetryQueued(ctx context.Context, id, lastError string) error
}

// BuildRunner runs the actual clone/build via an executor.
type BuildRunner interface {
	Perform(ctx context.Context, opts executor.Options) (bool, error)
}

// Acker acknowledges Redis stream messages.
type Acker interface {
	XAck(ctx context.Context, stream, group, id string) error
}

// Diagnoser enqueues auto-diagnosis for failed deployments (best effort).
type Diagnoser interface {
	EnqueueDiagnosis(ctx context.Context, deploymentID string) error
}

// Worker processes jobs one at a time (per consumer loop iteration).
type Worker struct {
	Repo      Repository
	Runner    BuildRunner
	Acker     Acker
	Diagnoser Diagnoser
	Logger    *slog.Logger
}

func (w *Worker) logger() *slog.Logger {
	if w.Logger != nil {
		return w.Logger
	}
	return slog.Default()
}

func isTerminal(status string) bool {
	return status == "READY" || status == "ERROR" || status == "CANCELLED"
}

// Process runs one job end-to-end. Returning an error means "do not ack"
// (the job stays pending and XAUTOCLAIM will retry it).
func (w *Worker) Process(ctx context.Context, workerID string, payload Payload, messageID string) error {
	log := w.logger()
	deploymentID := payload.DeploymentID

	if deploymentID == "" {
		log.Error("build job payload missing deploymentId, acking poison message", "message", messageID)
		return w.Acker.XAck(ctx, StreamName, GroupName, messageID)
	}

	deployment, err := w.Repo.GetDeployment(ctx, deploymentID)
	if errors.Is(err, store.ErrNotFound) {
		log.Warn("deployment not found in DB, skipping", "deployment", deploymentID)
		return w.Acker.XAck(ctx, StreamName, GroupName, messageID)
	}
	if err != nil {
		return fmt.Errorf("load deployment: %w", err)
	}

	if isTerminal(deployment.Status) {
		log.Info("deployment already terminal, acknowledging", "deployment", deploymentID, "status", deployment.Status)
		return w.Acker.XAck(ctx, StreamName, GroupName, messageID)
	}

	if deployment.AttemptCount >= maxAttempts {
		log.Error("deployment exceeded max attempts, marking ERROR", "deployment", deploymentID)
		if err := w.Repo.MarkMaxAttemptsExceeded(ctx, deploymentID); err != nil {
			return fmt.Errorf("mark max attempts: %w", err)
		}
		w.enqueueDiagnosis(ctx, deploymentID)
		return w.Acker.XAck(ctx, StreamName, GroupName, messageID)
	}

	until := time.Now().Add(10 * time.Minute)
	if err := w.Repo.LockDeployment(ctx, deploymentID, workerID, until); err != nil {
		return fmt.Errorf("lock deployment: %w", err)
	}
	log.Info("locked deployment", "worker", workerID, "deployment", deploymentID, "attempt", deployment.AttemptCount+1)

	success, err := w.Runner.Perform(ctx, executor.Options{
		DeploymentID:  deploymentID,
		RepositoryURL: payload.RepositoryURL,
		Branch:        payload.Branch,
		BuildCommand:  payload.BuildCommand,
		OutputDir:     payload.OutputDir,
		RootDir:       payload.RootDir,
		WorkerID:      workerID,
	})
	if err != nil {
		// Mirror TS catch: requeue in DB, keep stream message pending for retry.
		_ = w.Repo.MarkRetryQueued(ctx, deploymentID, err.Error())
		return fmt.Errorf("perform build: %w", err)
	}

	finalStatus := "ERROR"
	if success {
		finalStatus = "READY"
	}
	if err := w.Repo.SetTerminalStatus(ctx, deploymentID, finalStatus); err != nil {
		return fmt.Errorf("set terminal status: %w", err)
	}

	if !success {
		w.enqueueDiagnosis(ctx, deploymentID)
	}

	if err := w.Acker.XAck(ctx, StreamName, GroupName, messageID); err != nil {
		return fmt.Errorf("xack: %w", err)
	}
	log.Info("build job processed", "deployment", deploymentID, "status", finalStatus)
	return nil
}

func (w *Worker) enqueueDiagnosis(ctx context.Context, deploymentID string) {
	if w.Diagnoser == nil {
		return
	}
	if err := w.Diagnoser.EnqueueDiagnosis(ctx, deploymentID); err != nil {
		// Best-effort (TS parity): diagnosis failure never blocks the build flow.
		w.logger().Error("enqueue diagnosis failed (non-fatal)", "deployment", deploymentID, "error", err)
	}
}
