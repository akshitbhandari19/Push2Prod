// Package executor contains the two build execution backends (Docker CLI
// and Kubernetes Jobs) behind one interface, plus the pure builders for
// the docker-run argument list and the K8s Job manifest.
//
// Port of services/build-controller/src/build.ts (docker args) and
// k8s-executor.ts (buildJobManifest). The builders are pure functions so
// the exact spawn configuration is unit-testable without a daemon/cluster.
package executor

import (
	"fmt"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"push2prod/build-controller-go/internal/config"
)

// Options is everything an executor needs to spawn one build. CustomEnvVars
// is the pre-joined "KEY1=VAL1,KEY2=VAL2" string (same format as TS).
type Options struct {
	DeploymentID  string
	RepositoryURL string
	Branch        string
	BuildCommand  string
	OutputDir     string
	RootDir       string
	WorkerID      string
	CustomEnvVars string
}

// ContainerName returns the docker container name for a deployment
// (TS parity: build-runner-<first 8 chars of deploymentId>).
func ContainerName(deploymentID string) string {
	return "build-runner-" + shortID(deploymentID)
}

// JobName returns the K8s Job name (lowercase, first 8 chars — DNS safe
// for the hex/uuid ids this system generates).
func JobName(deploymentID string) string {
	return "build-runner-" + strings.ToLower(shortID(deploymentID))
}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// DockerArgs builds the exact `docker run` argument list the TS controller
// used (order matters for parity/logs): auto-remove, memory/swap/cpu
// cgroup limits, internal network, dropped capabilities, env passthrough,
// labels, image last.
func DockerArgs(cfg config.Config, opts Options) []string {
	containerName := ContainerName(opts.DeploymentID)
	return []string{
		"run",
		"--rm",
		"--name", containerName,
		"--memory", cfg.MemoryLimit,
		"--memory-swap", cfg.SwapLimit,
		"--cpus", cfg.CPULimit,
		"--network", "push2prod-internal",
		"--cap-drop", "ALL",
		"--security-opt", "no-new-privileges:true",
		"-e", fmt.Sprintf("DEPLOYMENT_ID=%s", opts.DeploymentID),
		"-e", fmt.Sprintf("REPO_URL=%s", opts.RepositoryURL),
		"-e", fmt.Sprintf("BRANCH=%s", opts.Branch),
		"-e", fmt.Sprintf("BUILD_CMD=%s", opts.BuildCommand),
		"-e", fmt.Sprintf("OUTPUT_DIR=%s", opts.OutputDir),
		"-e", fmt.Sprintf("ROOT_DIR=%s", opts.RootDir),
		"-e", fmt.Sprintf("DATABASE_URL=%s", cfg.RunnerDBURL),
		"-e", fmt.Sprintf("S3_ENDPOINT=%s", cfg.RunnerS3Endpoint),
		"-e", fmt.Sprintf("S3_BUCKET_NAME=%s", cfg.S3Bucket),
		"-e", fmt.Sprintf("S3_REGION=%s", cfg.S3Region),
		"-e", fmt.Sprintf("S3_FORCE_PATH_STYLE=%s", cfg.S3ForcePathStyle),
		"-e", fmt.Sprintf("S3_ACCESS_KEY_ID=%s", cfg.S3AccessKey),
		"-e", fmt.Sprintf("S3_SECRET_ACCESS_KEY=%s", cfg.S3SecretKey),
		"-e", fmt.Sprintf("CUSTOM_ENV_VARS=%s", opts.CustomEnvVars),
		"-e", "COREPACK_ENABLE_DOWNLOAD_PROMPT=0",
		"--label", fmt.Sprintf("push2prod.deployment=%s", opts.DeploymentID),
		"--label", fmt.Sprintf("push2prod.worker=%s", opts.WorkerID),
		cfg.RunnerImage,
	}
}

// BuildJobManifest builds the K8s Job object for one build (batch/v1).
// Mirrors buildJobManifest() in k8s-executor.ts: no retries, 15-minute
// active deadline, 1h TTL cleanup, zero-trust security contexts,
// credentials from the push2prod-secrets Secret, 5Gi emptyDir workspace.
func BuildJobManifest(cfg config.Config, opts Options) *batchv1.Job {
	jobName := JobName(opts.DeploymentID)

	secretEnv := func(name, key string) corev1.EnvVar {
		return corev1.EnvVar{
			Name: name,
			ValueFrom: &corev1.EnvVarSource{
				SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: "push2prod-secrets"},
					Key:                  key,
				},
			},
		}
	}
	buildEnv := []corev1.EnvVar{
		{Name: "DEPLOYMENT_ID", Value: opts.DeploymentID},
		{Name: "REPO_URL", Value: opts.RepositoryURL},
		{Name: "BRANCH", Value: opts.Branch},
		{Name: "BUILD_CMD", Value: opts.BuildCommand},
		{Name: "OUTPUT_DIR", Value: opts.OutputDir},
		{Name: "ROOT_DIR", Value: opts.RootDir},
		{Name: "CUSTOM_ENV_VARS", Value: opts.CustomEnvVars},
		{Name: "COREPACK_ENABLE_DOWNLOAD_PROMPT", Value: "0"},
		{Name: "NODE_ENV", Value: "production"},
	}
	secretEnvs := []corev1.EnvVar{
		secretEnv("DATABASE_URL", "DATABASE_URL"),
		secretEnv("S3_ENDPOINT", "S3_ENDPOINT"),
		secretEnv("S3_BUCKET_NAME", "S3_BUCKET_NAME"),
		secretEnv("S3_ACCESS_KEY_ID", "S3_ACCESS_KEY_ID"),
		secretEnv("S3_SECRET_ACCESS_KEY", "S3_SECRET_ACCESS_KEY"),
	}

	labels := map[string]string{
		"app":                         "build-runner",
		"app.kubernetes.io/component": "build-runner",
		"app.kubernetes.io/part-of":   "push2prod",
		"push2prod/deployment-id":     shortID(opts.DeploymentID),
		"push2prod/worker-id":         truncate(opts.WorkerID, 16),
	}
	podLabels := map[string]string{
		"app":                     "build-runner",
		"push2prod/deployment-id": shortID(opts.DeploymentID),
	}

	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      jobName,
			Namespace: cfg.K8sNamespace,
			Labels:    labels,
		},
		Spec: batchv1.JobSpec{
			BackoffLimit:            ptr.To[int32](0),
			TTLSecondsAfterFinished: ptr.To[int32](3600),
			ActiveDeadlineSeconds:   ptr.To[int64](900),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: podLabels},
				Spec: corev1.PodSpec{
					RestartPolicy:      corev1.RestartPolicyNever,
					ServiceAccountName: "build-runner-sa",
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot: ptr.To(true),
						RunAsUser:    ptr.To[int64](1001),
						RunAsGroup:   ptr.To[int64](1001),
						FSGroup:      ptr.To[int64](1001),
					},
					Containers: []corev1.Container{{
						Name:            "build-runner",
						Image:           cfg.BuildRunnerImageK8s,
						ImagePullPolicy: corev1.PullPolicy(cfg.ImagePullPolicy),
						SecurityContext: &corev1.SecurityContext{
							AllowPrivilegeEscalation: ptr.To(false),
							Capabilities: &corev1.Capabilities{
								Drop: []corev1.Capability{"ALL"},
							},
						},
						Resources: corev1.ResourceRequirements{
							Limits: corev1.ResourceList{
								corev1.ResourceMemory: resource.MustParse("1500Mi"),
								corev1.ResourceCPU:    resource.MustParse("2000m"),
							},
							Requests: corev1.ResourceList{
								corev1.ResourceMemory: resource.MustParse("256Mi"),
								corev1.ResourceCPU:    resource.MustParse("500m"),
							},
						},
						Env: append(buildEnv, secretEnvs...),
						VolumeMounts: []corev1.VolumeMount{{
							Name:      "build-workspace",
							MountPath: "/tmp/workspace",
						}},
					}},
					Volumes: []corev1.Volume{{
						Name: "build-workspace",
						VolumeSource: corev1.VolumeSource{
							EmptyDir: &corev1.EmptyDirVolumeSource{
								SizeLimit: ptr.To[resource.Quantity](resource.MustParse("5Gi")),
							},
						},
					}},
				},
			},
		},
	}
}

func truncate(s string, max int) string {
	if len(s) > max {
		return s[:max]
	}
	return s
}
