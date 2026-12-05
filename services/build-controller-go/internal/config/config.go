// Package config holds the build-controller environment configuration.
//
// Port of the env handling spread across the TS build-controller
// (build.ts / k8s-executor.ts). Defaults match the TS fallbacks exactly.
package config

import (
	"os"
)

// Config is the runtime configuration of the build controller.
type Config struct {
	BuildMode string // "docker" (default) | "kubernetes"

	DatabaseURL  string
	RedisURL     string
	RedisHostURL string // alias used by compose; RedisURL wins when set

	RunnerImage string

	// Runner credentials passed through to the build-runner container.
	RunnerDBURL      string
	RunnerS3Endpoint string
	S3Bucket         string
	S3Region         string
	S3ForcePathStyle string
	S3AccessKey      string
	S3SecretKey      string

	// Docker resource limits for the runner container.
	MemoryLimit string
	SwapLimit   string
	CPULimit    string

	// Kubernetes mode.
	K8sNamespace        string
	ImagePullPolicy     string
	BuildRunnerImageK8s string
}

// FromEnv builds Config from environment variables with TS-identical defaults.
func FromEnv() Config {
	runnerDB := firstEnv("BUILD_RUNNER_DB_URL", "DATABASE_URL")
	if runnerDB == "" {
		runnerDB = "postgresql://postgres:postgres@postgres:5432/push2prod"
	}
	runnerImage := envOr("BUILD_RUNNER_IMAGE", "push2prod/build-runner")
	k8sImage := envOr("BUILD_RUNNER_IMAGE", "push2prod/build-runner:latest")

	return Config{
		BuildMode: envOr("BUILD_MODE", "docker"),

		DatabaseURL:  envOr("DATABASE_URL", "postgresql://postgres:postgres@localhost:5433/PUSH2PROD"),
		RedisURL:     envOr("REDIS_URL", "redis://localhost:6380"),
		RedisHostURL: os.Getenv("REDIS_HOST_URL"),

		RunnerImage: runnerImage,

		RunnerDBURL:      runnerDB,
		RunnerS3Endpoint: firstEnv("BUILD_RUNNER_S3_ENDPOINT", "S3_ENDPOINT"),
		S3Bucket:         envOr("S3_BUCKET_NAME", "push2prod-builds"),
		S3Region:         envOr("S3_REGION", "us-east-1"),
		S3ForcePathStyle: envOr("S3_FORCE_PATH_STYLE", "false"),
		S3AccessKey:      firstEnv("S3_ACCESS_KEY", "S3_ACCESS_KEY_ID"),
		S3SecretKey:      firstEnv("S3_SECRET_KEY", "S3_SECRET_ACCESS_KEY"),

		MemoryLimit: envOr("BUILD_MEMORY_LIMIT", "1800m"),
		SwapLimit:   envOr("BUILD_SWAP_LIMIT", "3500m"),
		CPULimit:    envOr("BUILD_CPU_LIMIT", "2"),

		K8sNamespace:        envOr("K8S_NAMESPACE", "push2prod"),
		ImagePullPolicy:     envOr("IMAGE_PULL_POLICY", "Never"),
		BuildRunnerImageK8s: k8sImage,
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
