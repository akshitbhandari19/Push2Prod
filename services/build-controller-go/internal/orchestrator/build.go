// Package orchestrator runs one build: status/log events around the
// selected executor (docker or kubernetes). Port of performCloneAndBuild
// from the TS build-controller (services/build-controller/src/build.ts).
//
// Final READY/ERROR status + unlock is owned by the worker (single
// writer); this layer only records progress events and, on docker-mode
// failure, mirrors the TS behaviour of marking ERROR unless CANCELLED.
package orchestrator

import (
	"context"
	"fmt"
	"log/slog"

	"push2prod/build-controller-go/internal/config"
	"push2prod/build-controller-go/internal/executor"
)

// Repository is the slice of store.Repository the orchestration needs.
type Repository interface {
	SetStatus(ctx context.Context, id, status string) error
	LogEvent(ctx context.Context, deploymentID, message, eventType string) error
	ProjectEnvVars(ctx context.Context, deploymentID string) (string, error)
	DeploymentStatus(ctx context.Context, id string) (string, error)
}

// Orchestrator runs builds via the configured executor.
type Orchestrator struct {
	cfg      config.Config
	repo     Repository
	executor executor.Executor
	logger   *slog.Logger
}

// New wires the orchestrator with the mode-appropriate executor.
func New(cfg config.Config, repo Repository, exec executor.Executor, logger *slog.Logger) *Orchestrator {
	if logger == nil {
		logger = slog.Default()
	}
	return &Orchestrator{cfg: cfg, repo: repo, executor: exec, logger: logger}
}

func (o *Orchestrator) logEvent(ctx context.Context, deploymentID, message, eventType string) {
	if err := o.repo.LogEvent(ctx, deploymentID, message, eventType); err != nil {
		o.logger.Warn("build log event failed (non-critical)", "deployment", deploymentID, "error", err)
	}
}

func (o *Orchestrator) failUnexpected(ctx context.Context, opts executor.Options, mode string, err error) bool {
	o.logger.Error("unexpected build error", "worker", opts.WorkerID, "deployment", opts.DeploymentID, "mode", mode, "error", err)
	prefix := "BUILD FAILED"
	if mode == "kubernetes" {
		prefix = "BUILD FAILED (K8s)"
	}
	o.logEvent(ctx, opts.DeploymentID, fmt.Sprintf("%s: %v", prefix, err), "ERROR")
	_ = o.repo.SetStatus(ctx, opts.DeploymentID, "ERROR")
	return false
}

// Perform runs one build and reports success. A returned error means the
// pre-build DB steps failed (worker will requeue) — executor failures are
// reported as success=false like the TS version.
func (o *Orchestrator) Perform(ctx context.Context, opts executor.Options) (bool, error) {
	mode := o.cfg.BuildMode
	o.logger.Info("build started", "worker", opts.WorkerID, "mode", mode, "deployment", opts.DeploymentID)

	if err := o.repo.SetStatus(ctx, opts.DeploymentID, "BUILDING"); err != nil {
		return false, fmt.Errorf("mark BUILDING: %w", err)
	}
	o.logEvent(ctx, opts.DeploymentID,
		fmt.Sprintf("[%s] Build started (mode: %s)", opts.WorkerID, mode), "START")

	customEnvVars, err := o.repo.ProjectEnvVars(ctx, opts.DeploymentID)
	if err != nil {
		return o.failUnexpected(ctx, opts, mode, err), nil
	}
	opts.CustomEnvVars = customEnvVars

	if mode == "kubernetes" {
		o.logEvent(ctx, opts.DeploymentID, "Spawning isolated build container: push2prod/build-runner", "INFO")
		success, _, err := o.executor.Run(ctx, opts)
		if err != nil {
			return o.failUnexpected(ctx, opts, mode, err), nil
		}
		return success, nil
	}

	// Docker mode (default).
	o.logEvent(ctx, opts.DeploymentID,
		fmt.Sprintf("Spawning isolated build container: %s", o.cfg.RunnerImage), "INFO")

	success, exitCode, err := o.executor.Run(ctx, opts)
	if err != nil {
		return o.failUnexpected(ctx, opts, mode, err), nil
	}
	if success {
		o.logEvent(ctx, opts.DeploymentID, "Build container exited successfully (exit code 0).", "END")
		return true, nil
	}

	status, _ := o.repo.DeploymentStatus(ctx, opts.DeploymentID)
	if status != "CANCELLED" {
		o.logEvent(ctx, opts.DeploymentID,
			fmt.Sprintf("Build container exited with error (exit code %d).", exitCode), "ERROR")
		_ = o.repo.SetStatus(ctx, opts.DeploymentID, "ERROR")
	}
	return false, nil
}
