// Kubernetes executor runtime: create Job → poll status → stream pod logs.
// Port of spawnK8sJob/waitForJobCompletion/streamJobLogs/cancelJob from
// k8s-executor.ts. Manifest construction is in manifest.go.
package executor

import (
	"bufio"
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"push2prod/build-controller-go/internal/config"
)

// K8sExecutor runs builds as Kubernetes Jobs.
type K8sExecutor struct {
	cfg       config.Config
	client    kubernetes.Interface
	status    StatusSource
	logger    *slog.Logger
	namespace string
}

// NewK8sExecutor builds a clientset from in-cluster config when running
// inside a cluster (KUBERNETES_SERVICE_HOST set), else from kubeconfig
// (~/.kube/config or KUBECONFIG) — same loading order as the TS version.
func NewK8sExecutor(cfg config.Config, status StatusSource, logger *slog.Logger) (*K8sExecutor, error) {
	if logger == nil {
		logger = slog.Default()
	}

	var restCfg *rest.Config
	var err error
	if os.Getenv("KUBERNETES_SERVICE_HOST") != "" {
		restCfg, err = rest.InClusterConfig()
		if err == nil {
			logger.Info("running inside cluster — using in-cluster config")
		}
	} else {
		restCfg, err = clientcmd.BuildConfigFromFlags("", clientcmd.RecommendedHomeFile)
		if err == nil {
			logger.Info("running outside cluster — using kubeconfig")
		}
	}
	if err != nil {
		return nil, fmt.Errorf("build kube config: %w", err)
	}

	clientset, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		return nil, fmt.Errorf("create kubernetes client: %w", err)
	}
	return &K8sExecutor{
		cfg:       cfg,
		client:    clientset,
		status:    status,
		logger:    logger,
		namespace: cfg.K8sNamespace,
	}, nil
}

// NewK8sExecutorWithClient allows injecting a fake clientset in tests/deployments.
func NewK8sExecutorWithClient(cfg config.Config, client kubernetes.Interface, status StatusSource, logger *slog.Logger) *K8sExecutor {
	if logger == nil {
		logger = slog.Default()
	}
	return &K8sExecutor{cfg: cfg, client: client, status: status, logger: logger, namespace: cfg.K8sNamespace}
}

func (e *K8sExecutor) logEvent(ctx context.Context, deploymentID, message, eventType string) {
	if err := e.status.LogEvent(ctx, deploymentID, message, eventType); err != nil {
		e.logger.Warn("failed to write log to DB (non-critical)", "message", message, "error", err)
	}
}

func (e *K8sExecutor) deleteJob(ctx context.Context, jobName string) {
	background := metav1.DeletePropagationBackground
	err := e.client.BatchV1().Jobs(e.namespace).Delete(ctx, jobName, metav1.DeleteOptions{
		PropagationPolicy: &background,
	})
	if err != nil && !apierrors.IsNotFound(err) {
		e.logger.Warn("could not delete job", "job", jobName, "error", err)
		return
	}
	e.logger.Info("job deleted (cancellation/timeout)", "job", jobName)
}

type jobResult string

const (
	jobSuccess   jobResult = "success"
	jobFailure   jobResult = "failure"
	jobTimeout   jobResult = "timeout"
	jobCancelled jobResult = "cancelled"
)

func (e *K8sExecutor) waitForCompletion(
	ctx context.Context,
	jobName string,
	cancelled *atomic.Bool,
) jobResult {
	deadline := time.NewTimer(15 * time.Minute)
	defer deadline.Stop()
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return jobFailure
		case <-deadline.C:
			e.logger.Error("job timed out after 15 minutes", "job", jobName)
			return jobTimeout
		case <-ticker.C:
		}

		if cancelled.Load() {
			return jobCancelled
		}

		job, err := e.client.BatchV1().Jobs(e.namespace).Get(ctx, jobName, metav1.GetOptions{})
		if err != nil {
			if apierrors.IsNotFound(err) {
				e.logger.Error("job not found — may have been deleted", "job", jobName)
				return jobFailure
			}
			e.logger.Warn("error checking job status (will retry)", "error", err)
			continue
		}
		if job.Status.Succeeded > 0 {
			e.logger.Info("job completed successfully", "job", jobName)
			return jobSuccess
		}
		if job.Status.Failed > 0 {
			e.logger.Error("job failed", "job", jobName, "failedPods", job.Status.Failed)
			return jobFailure
		}
		e.logger.Info("job running", "job", jobName, "active", job.Status.Active)
	}
}

func (e *K8sExecutor) streamJobLogs(ctx context.Context, jobName string) {
	pods, err := e.client.CoreV1().Pods(e.namespace).List(ctx, metav1.ListOptions{
		LabelSelector: "job-name=" + jobName,
	})
	if err != nil {
		e.logger.Warn("could not list pods for job logs", "error", err)
		return
	}
	if len(pods.Items) == 0 {
		e.logger.Warn("no pods found for job", "job", jobName)
		return
	}
	podName := pods.Items[0].Name

	logStream, err := e.client.CoreV1().Pods(e.namespace).GetLogs(podName, &corev1.PodLogOptions{
		Container: "build-runner",
	}).Stream(ctx)
	if err != nil {
		e.logger.Warn("could not fetch pod logs", "error", err)
		return
	}
	defer logStream.Close()

	e.logger.Info("=== Pod Logs ===", "pod", podName)
	scanner := bufio.NewScanner(logStream)
	scanner.Buffer(make([]byte, 0, 64*1024), 10*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line != "" {
			e.logger.Info("[build-runner-pod] " + line)
		}
	}
}

// Run creates the Job, polls cancellation + completion, streams pod logs.
// Returns -1 exit code (K8s has no process exit code at this layer).
func (e *K8sExecutor) Run(ctx context.Context, opts Options) (bool, int, error) {
	jobName := JobName(opts.DeploymentID)

	// Existing job (retry scenario) → delete first, like TS.
	if _, err := e.client.BatchV1().Jobs(e.namespace).Get(ctx, jobName, metav1.GetOptions{}); err == nil {
		e.logger.Warn("job already exists — deleting old job first", "job", jobName)
		e.deleteJob(ctx, jobName)
		select {
		case <-ctx.Done():
			return false, -1, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	} else if !apierrors.IsNotFound(err) {
		return false, -1, fmt.Errorf("check existing job: %w", err)
	}

	e.logEvent(ctx, opts.DeploymentID, "Creating K8s Job: "+jobName, "START")
	manifest := BuildJobManifest(e.cfg, opts)
	if _, err := e.client.BatchV1().Jobs(e.namespace).Create(ctx, manifest, metav1.CreateOptions{}); err != nil {
		e.logger.Error("failed to create K8s Job", "error", err)
		e.logEvent(ctx, opts.DeploymentID, "Failed to create K8s Job: "+err.Error(), "ERROR")
		return false, -1, nil
	}
	e.logger.Info("job created", "job", jobName, "namespace", e.namespace)
	e.logEvent(ctx, opts.DeploymentID, "Spawning isolated build container: "+e.cfg.BuildRunnerImageK8s, "INFO")

	// Cancellation poller.
	var cancelled atomic.Bool
	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				status, err := e.status.DeploymentStatus(ctx, opts.DeploymentID)
				if err != nil || status != "CANCELLED" || cancelled.Load() {
					continue
				}
				cancelled.Store(true)
				e.logger.Info("deployment cancelled — deleting job", "job", jobName)
				e.deleteJob(ctx, jobName)
				e.logEvent(ctx, opts.DeploymentID, "Build cancelled — K8s Job deleted.", "WARNING")
				return
			}
		}
	}()

	result := e.waitForCompletion(ctx, jobName, &cancelled)
	<-pollDone

	if cancelled.Load() {
		return false, -1, nil
	}

	// Pod logs for debugging (best effort, controller logs only).
	e.streamJobLogs(ctx, jobName)

	switch result {
	case jobSuccess:
		e.logEvent(ctx, opts.DeploymentID, "K8s Job "+jobName+" completed successfully.", "END")
		return true, -1, nil
	case jobTimeout:
		e.logEvent(ctx, opts.DeploymentID, "K8s Job "+jobName+" timed out after 15 minutes.", "ERROR")
		e.deleteJob(ctx, jobName)
		return false, -1, nil
	case jobCancelled:
		return false, -1, nil
	default:
		e.logEvent(ctx, opts.DeploymentID, "K8s Job "+jobName+" failed. Check pod logs.", "ERROR")
		return false, -1, nil
	}
}

var _ Executor = (*K8sExecutor)(nil)
