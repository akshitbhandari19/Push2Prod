// Package executor runtime: Docker CLI executor and Kubernetes Job executor.
//
// Port of the spawn/wait/cancel logic in build.ts (docker mode) and
// k8s-executor.ts (kubernetes mode). Manifest/args construction lives in
// manifest.go (pure, tested); this file owns process/cluster interaction.
package executor

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os/exec"
	"strings"
	"time"

	"push2prod/build-controller-go/internal/config"
)

// StatusSource is the slice of the repository executors depend on
// (cancellation polling + build-log events).
type StatusSource interface {
	DeploymentStatus(ctx context.Context, deploymentID string) (string, error)
	LogEvent(ctx context.Context, deploymentID, message, eventType string) error
}

// Executor spawns one ephemeral build and waits for it.
// exitCode is the runner exit code (docker) or -1 (kubernetes).
type Executor interface {
	Run(ctx context.Context, opts Options) (success bool, exitCode int, err error)
}

// ----------------------------------------------------------------------------
// Docker executor: `docker run` via the CLI (docker.sock sibling pattern)
// ----------------------------------------------------------------------------

// DockerExecutor runs builds with the docker CLI, like the TS controller.
type DockerExecutor struct {
	cfg    config.Config
	status StatusSource
	logger *slog.Logger
}

// NewDockerExecutor builds the docker-mode executor.
func NewDockerExecutor(cfg config.Config, status StatusSource, logger *slog.Logger) *DockerExecutor {
	if logger == nil {
		logger = slog.Default()
	}
	return &DockerExecutor{cfg: cfg, status: status, logger: logger}
}

func shortOf(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func scanLines(reader io.Reader, fn func(string)) {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 0, 64*1024), 10*1024*1024) // long minified lines happen
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line != "" {
			fn(line)
		}
	}
}

// Run spawns the runner container, streams its output to this process's
// logs, and polls the DB every 5s for cancellation (docker stop).
func (e *DockerExecutor) Run(ctx context.Context, opts Options) (bool, int, error) {
	args := DockerArgs(e.cfg, opts)
	containerName := ContainerName(opts.DeploymentID)
	prefix := fmt.Sprintf("[build-runner:%s]", shortOf(opts.DeploymentID))

	cmd := exec.CommandContext(ctx, "docker", args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return false, 1, fmt.Errorf("docker stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return false, 1, fmt.Errorf("docker stderr pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return false, 1, fmt.Errorf("spawn docker: %w", err)
	}

	go scanLines(stdout, func(line string) { e.logger.Info(prefix + " " + line) })
	go scanLines(stderr, func(line string) { e.logger.Warn(prefix + " " + line) })

	// Cancellation poller (TS parity: DB status every 5s → docker stop).
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				status, err := e.status.DeploymentStatus(ctx, opts.DeploymentID)
				if err != nil || status != "CANCELLED" {
					continue
				}
				e.logger.Info("deployment cancelled, stopping container", "container", containerName)
				stopCmd := exec.CommandContext(ctx, "docker", "stop", containerName, "--time", "5")
				if err := stopCmd.Run(); err == nil {
					_ = e.status.LogEvent(ctx, opts.DeploymentID,
						"Build container stopped due to cancellation.", "WARNING")
				}
				return
			}
		}
	}()

	waitErr := cmd.Wait()
	<-done

	exitCode := 0
	if waitErr != nil {
		if exitErr, ok := waitErr.(*exec.ExitError); ok {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = 1
			e.logger.Error("docker wait failed", "error", waitErr)
		}
	}
	return exitCode == 0, exitCode, nil
}

// ----------------------------------------------------------------------------
// Kubernetes executor: Job API (no docker socket needed)
// ----------------------------------------------------------------------------

// Compile-time interface check.
var _ Executor = (*DockerExecutor)(nil)
