package worker

import (
	"context"
	"errors"
	"testing"
	"time"

	"push2prod/build-controller-go/internal/executor"
	"push2prod/build-controller-go/internal/store"
)

// --- fakes ---

type fakeRepo struct {
	deployment *store.Deployment
	getErr     error

	locked          bool
	terminalStatus  string
	maxAttemptsHit  bool
	retryQueuedWith string
}

func (r *fakeRepo) GetDeployment(_ context.Context, _ string) (*store.Deployment, error) {
	if r.getErr != nil {
		return nil, r.getErr
	}
	if r.deployment == nil {
		return nil, store.ErrNotFound
	}
	return r.deployment, nil
}

func (r *fakeRepo) LockDeployment(_ context.Context, _, _ string, _ time.Time) error {
	r.locked = true
	return nil
}

func (r *fakeRepo) SetTerminalStatus(_ context.Context, _, status string) error {
	r.terminalStatus = status
	return nil
}

func (r *fakeRepo) MarkMaxAttemptsExceeded(_ context.Context, _ string) error {
	r.maxAttemptsHit = true
	return nil
}

func (r *fakeRepo) MarkRetryQueued(_ context.Context, _, lastError string) error {
	r.retryQueuedWith = lastError
	return nil
}

type fakeRunner struct {
	success bool
	err     error
	called  bool
	opts    executor.Options
}

func (r *fakeRunner) Perform(_ context.Context, opts executor.Options) (bool, error) {
	r.called = true
	r.opts = opts
	return r.success, r.err
}

type fakeAcker struct{ acked []string }

func (a *fakeAcker) XAck(_ context.Context, stream, group, id string) error {
	a.acked = append(a.acked, id)
	return nil
}

type fakeDiagnoser struct{ enqueued []string }

func (d *fakeDiagnoser) EnqueueDiagnosis(_ context.Context, deploymentID string) error {
	d.enqueued = append(d.enqueued, deploymentID)
	return nil
}

func payload(id string) Payload {
	return Payload{
		DeploymentID:  id,
		RepositoryURL: "https://github.com/user/repo.git",
		Branch:        "main",
		BuildCommand:  "npm run build",
		OutputDir:     ".next",
		RootDir:       ".",
	}
}

func newWorker(repo *fakeRepo, runner *fakeRunner) (*Worker, *fakeAcker, *fakeDiagnoser) {
	acker := &fakeAcker{}
	diagnoser := &fakeDiagnoser{}
	return &Worker{Repo: repo, Runner: runner, Acker: acker, Diagnoser: diagnoser}, acker, diagnoser
}

func TestProcessSuccessLocksBuildsReadyAndAcks(t *testing.T) {
	repo := &fakeRepo{deployment: &store.Deployment{ID: "d1", Status: "QUEUED", AttemptCount: 0}}
	runner := &fakeRunner{success: true}
	w, acker, diagnoser := newWorker(repo, runner)

	if err := w.Process(context.Background(), "worker-1", payload("d1"), "m1"); err != nil {
		t.Fatal(err)
	}
	if !repo.locked {
		t.Fatal("expected deployment to be locked")
	}
	if !runner.called || runner.opts.DeploymentID != "d1" || runner.opts.WorkerID != "worker-1" {
		t.Fatalf("runner not called correctly: %+v", runner.opts)
	}
	if repo.terminalStatus != "READY" {
		t.Fatalf("expected READY, got %q", repo.terminalStatus)
	}
	if len(acker.acked) != 1 || acker.acked[0] != "m1" {
		t.Fatalf("expected ack m1, got %v", acker.acked)
	}
	if len(diagnoser.enqueued) != 0 {
		t.Fatalf("success should not enqueue diagnosis, got %v", diagnoser.enqueued)
	}
}

func TestProcessFailureEnqueuesDiagnosis(t *testing.T) {
	repo := &fakeRepo{deployment: &store.Deployment{ID: "d1", Status: "QUEUED"}}
	runner := &fakeRunner{success: false}
	w, acker, diagnoser := newWorker(repo, runner)

	if err := w.Process(context.Background(), "worker-1", payload("d1"), "m1"); err != nil {
		t.Fatal(err)
	}
	if repo.terminalStatus != "ERROR" {
		t.Fatalf("expected ERROR, got %q", repo.terminalStatus)
	}
	if len(diagnoser.enqueued) != 1 || diagnoser.enqueued[0] != "d1" {
		t.Fatalf("expected diagnosis enqueue for d1, got %v", diagnoser.enqueued)
	}
	if len(acker.acked) != 1 {
		t.Fatalf("expected ack, got %v", acker.acked)
	}
}

func TestProcessTerminalDeploymentAcksWithoutBuilding(t *testing.T) {
	repo := &fakeRepo{deployment: &store.Deployment{ID: "d1", Status: "READY"}}
	runner := &fakeRunner{success: true}
	w, acker, _ := newWorker(repo, runner)

	if err := w.Process(context.Background(), "worker-1", payload("d1"), "m1"); err != nil {
		t.Fatal(err)
	}
	if runner.called {
		t.Fatal("terminal deployment must not rebuild (idempotency)")
	}
	if len(acker.acked) != 1 {
		t.Fatalf("expected ack, got %v", acker.acked)
	}
}

func TestProcessNotFoundAcks(t *testing.T) {
	repo := &fakeRepo{deployment: nil}
	runner := &fakeRunner{success: true}
	w, acker, _ := newWorker(repo, runner)

	if err := w.Process(context.Background(), "worker-1", payload("missing"), "m1"); err != nil {
		t.Fatal(err)
	}
	if runner.called || len(acker.acked) != 1 {
		t.Fatalf("expected ack without build, called=%v acked=%v", runner.called, acker.acked)
	}
}

func TestProcessMaxAttemptsMarksErrorAndEnqueuesDiagnosis(t *testing.T) {
	repo := &fakeRepo{deployment: &store.Deployment{ID: "d1", Status: "QUEUED", AttemptCount: 3}}
	runner := &fakeRunner{success: true}
	w, acker, diagnoser := newWorker(repo, runner)

	if err := w.Process(context.Background(), "worker-1", payload("d1"), "m1"); err != nil {
		t.Fatal(err)
	}
	if runner.called {
		t.Fatal("max-attempts deployment must not build again")
	}
	if !repo.maxAttemptsHit {
		t.Fatal("expected MarkMaxAttemptsExceeded")
	}
	if len(diagnoser.enqueued) != 1 {
		t.Fatalf("expected diagnosis enqueue, got %v", diagnoser.enqueued)
	}
	if len(acker.acked) != 1 {
		t.Fatalf("expected ack, got %v", acker.acked)
	}
}

func TestProcessRunnerErrorRequeuesWithoutAck(t *testing.T) {
	repo := &fakeRepo{deployment: &store.Deployment{ID: "d1", Status: "QUEUED"}}
	runner := &fakeRunner{err: errors.New("db exploded")}
	w, acker, _ := newWorker(repo, runner)

	err := w.Process(context.Background(), "worker-1", payload("d1"), "m1")
	if err == nil {
		t.Fatal("expected error (no ack, XAUTOCLAIM retry)")
	}
	if repo.retryQueuedWith != "db exploded" {
		t.Fatalf("expected retry-queued with perform error, got %q", repo.retryQueuedWith)
	}
	if len(acker.acked) != 0 {
		t.Fatalf("must not ack on runner error, got %v", acker.acked)
	}
}

func TestProcessMissingDeploymentIDACKsPoison(t *testing.T) {
	repo := &fakeRepo{}
	runner := &fakeRunner{}
	w, acker, _ := newWorker(repo, runner)

	if err := w.Process(context.Background(), "worker-1", Payload{}, "m-poison"); err != nil {
		t.Fatal(err)
	}
	if len(acker.acked) != 1 || acker.acked[0] != "m-poison" {
		t.Fatalf("poison message should be acked once, got %v", acker.acked)
	}
	if runner.called {
		t.Fatal("poison payload must not build")
	}
}
