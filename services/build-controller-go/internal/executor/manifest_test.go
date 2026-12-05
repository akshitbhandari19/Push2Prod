package executor

import (
	"strings"
	"testing"

	"push2prod/build-controller-go/internal/config"
)

func testConfig() config.Config {
	return config.Config{
		RunnerImage:         "push2prod/build-runner",
		RunnerDBURL:         "postgresql://postgres:postgres@postgres:5432/PUSH2PROD",
		RunnerS3Endpoint:    "http://minio:9000",
		S3Bucket:            "push2prod-builds",
		S3Region:            "us-east-1",
		S3ForcePathStyle:    "true",
		S3AccessKey:         "minioadmin",
		S3SecretKey:         "minioadmin",
		MemoryLimit:         "1800m",
		SwapLimit:           "3500m",
		CPULimit:            "2",
		K8sNamespace:        "push2prod",
		ImagePullPolicy:     "Never",
		BuildRunnerImageK8s: "push2prod/build-runner:latest",
	}
}

func testOptions() Options {
	return Options{
		DeploymentID:  "30cadf6b-1234-5678-9abc-def012345678",
		RepositoryURL: "https://github.com/user/repo.git",
		Branch:        "main",
		BuildCommand:  "npm run build",
		OutputDir:     ".next",
		RootDir:       ".",
		WorkerID:      "worker-abcd",
		CustomEnvVars: "API_URL=https://x",
	}
}

func TestContainerAndJobNames(t *testing.T) {
	if got := ContainerName("30cadf6b-1234"); got != "build-runner-30cadf6b" {
		t.Fatalf("container name = %q", got)
	}
	if got := JobName("30CADF6B-1234"); got != "build-runner-30cadf6b" {
		t.Fatalf("job name should be lowercased, got %q", got)
	}
}

func TestDockerArgsParity(t *testing.T) {
	args := DockerArgs(testConfig(), testOptions())
	joined := strings.Join(args, " ")

	// Image must be the last argument (docker run treats it as the command).
	if args[len(args)-1] != "push2prod/build-runner" {
		t.Fatalf("last arg should be image, got %q (all: %v)", args[len(args)-1], args)
	}
	for _, want := range []string{
		"--rm",
		"--name build-runner-30cadf6b",
		"--memory 1800m",
		"--memory-swap 3500m",
		"--cpus 2",
		"--network push2prod-internal",
		"--cap-drop ALL",
		"no-new-privileges:true",
		"DEPLOYMENT_ID=30cadf6b-1234-5678-9abc-def012345678",
		"REPO_URL=https://github.com/user/repo.git",
		"BRANCH=main",
		"BUILD_CMD=npm run build",
		"OUTPUT_DIR=.next",
		"ROOT_DIR=.",
		"DATABASE_URL=postgresql://postgres:postgres@postgres:5432/PUSH2PROD",
		"S3_ENDPOINT=http://minio:9000",
		"S3_BUCKET_NAME=push2prod-builds",
		"S3_ACCESS_KEY_ID=minioadmin",
		"S3_SECRET_ACCESS_KEY=minioadmin",
		"CUSTOM_ENV_VARS=API_URL=https://x",
		"COREPACK_ENABLE_DOWNLOAD_PROMPT=0",
		"push2prod.deployment=30cadf6b-1234-5678-9abc-def012345678",
		"push2prod.worker=worker-abcd",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("docker args missing %q\nargs: %v", want, args)
		}
	}
}

func TestBuildJobManifest(t *testing.T) {
	job := BuildJobManifest(testConfig(), testOptions())

	if job.Name != "build-runner-30cadf6b" {
		t.Fatalf("job name = %q", job.Name)
	}
	if job.Namespace != "push2prod" {
		t.Fatalf("namespace = %q", job.Namespace)
	}
	if job.Labels["push2prod/deployment-id"] != "30cadf6b" {
		t.Fatalf("deployment label = %q", job.Labels["push2prod/deployment-id"])
	}
	if job.Spec.BackoffLimit == nil || *job.Spec.BackoffLimit != 0 {
		t.Fatalf("backoffLimit should be 0, got %v", job.Spec.BackoffLimit)
	}
	if job.Spec.ActiveDeadlineSeconds == nil || *job.Spec.ActiveDeadlineSeconds != 900 {
		t.Fatalf("activeDeadlineSeconds should be 900, got %v", job.Spec.ActiveDeadlineSeconds)
	}
	if job.Spec.TTLSecondsAfterFinished == nil || *job.Spec.TTLSecondsAfterFinished != 3600 {
		t.Fatalf("ttlSecondsAfterFinished should be 3600, got %v", job.Spec.TTLSecondsAfterFinished)
	}

	podSpec := job.Spec.Template.Spec
	if podSpec.RestartPolicy != "Never" {
		t.Fatalf("restartPolicy = %q", podSpec.RestartPolicy)
	}
	if podSpec.ServiceAccountName != "build-runner-sa" {
		t.Fatalf("serviceAccount = %q", podSpec.ServiceAccountName)
	}
	if podSpec.SecurityContext == nil || podSpec.SecurityContext.RunAsUser == nil || *podSpec.SecurityContext.RunAsUser != 1001 {
		t.Fatalf("pod securityContext runAsUser should be 1001")
	}
	if len(podSpec.Volumes) != 1 || podSpec.Volumes[0].EmptyDir == nil || podSpec.Volumes[0].EmptyDir.SizeLimit == nil {
		t.Fatalf("expected one emptyDir volume with sizeLimit")
	}

	if len(podSpec.Containers) != 1 {
		t.Fatalf("expected 1 container, got %d", len(podSpec.Containers))
	}
	container := podSpec.Containers[0]
	if container.Image != "push2prod/build-runner:latest" {
		t.Fatalf("image = %q", container.Image)
	}
	if container.ImagePullPolicy != "Never" {
		t.Fatalf("imagePullPolicy = %q", container.ImagePullPolicy)
	}
	if container.SecurityContext == nil || container.SecurityContext.AllowPrivilegeEscalation == nil || *container.SecurityContext.AllowPrivilegeEscalation {
		t.Fatalf("allowPrivilegeEscalation must be false")
	}
	// Resource limits/requests (the cgroup story, K8s edition)
	if got := container.Resources.Limits.Memory().String(); got != "1500Mi" {
		t.Fatalf("memory limit = %s", got)
	}
	if got := container.Resources.Limits.Cpu().String(); got != "2" {
		t.Fatalf("cpu limit = %s", got)
	}
	if got := container.Resources.Requests.Memory().String(); got != "256Mi" {
		t.Fatalf("memory request = %s", got)
	}

	// Env: build vars by value, credentials by secret reference.
	envByName := map[string]string{}
	secretRefByName := map[string]string{}
	for _, e := range container.Env {
		if e.ValueFrom != nil && e.ValueFrom.SecretKeyRef != nil {
			secretRefByName[e.Name] = e.ValueFrom.SecretKeyRef.Name + "/" + e.ValueFrom.SecretKeyRef.Key
		} else {
			envByName[e.Name] = e.Value
		}
	}
	if envByName["REPO_URL"] != "https://github.com/user/repo.git" {
		t.Fatalf("REPO_URL = %q", envByName["REPO_URL"])
	}
	if envByName["CUSTOM_ENV_VARS"] != "API_URL=https://x" {
		t.Fatalf("CUSTOM_ENV_VARS = %q", envByName["CUSTOM_ENV_VARS"])
	}
	for _, name := range []string{"DATABASE_URL", "S3_ENDPOINT", "S3_BUCKET_NAME", "S3_ACCESS_KEY_ID", "S3_SECRET_ACCESS_KEY"} {
		if secretRefByName[name] != "push2prod-secrets/"+name {
			t.Errorf("secret ref for %s = %q", name, secretRefByName[name])
		}
	}
}
