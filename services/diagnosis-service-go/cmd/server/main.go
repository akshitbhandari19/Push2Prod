// Command server is the Go diagnosis-service HTTP API.
//
// Port of the TypeScript prototype (services/diagnosis-service/src/index.ts
// + routes/diagnosis.ts). Same endpoints, same JSON shapes, same ownership
// model (api-gateway injects x-user-id after session validation):
//
//	POST /diagnosis/deployments/{id}/diagnose   generate diagnosis
//	GET  /diagnosis/deployments/{id}            fetch saved diagnosis
//	POST /diagnosis/deployments/{id}/ingest     ingest chunks only (debug/eval)
//	GET  /health                                DB + pgvector + providers
//
// The Redis auto-diagnosis consumer (internal/consumer) runs alongside
// the HTTP server in a goroutine — Redis down ho toh bhi manual
// POST /diagnose endpoint kaam karta hai.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"push2prod/diagnosis-service-go/internal/consumer"
	"push2prod/diagnosis-service-go/internal/diagnosis"
	"push2prod/diagnosis-service-go/internal/embeddings"
	"push2prod/diagnosis-service-go/internal/generate"
)

type server struct {
	svc       *diagnosis.Service
	embedName string
	genName   string
	redisPing func(ctx context.Context) error // optional, wired by consumer stage
}

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	slog.SetDefault(logger)

	port := envOr("DIAGNOSIS_SERVICE_PORT", "3003")
	databaseURL := envOr("DATABASE_URL", "postgresql://postgres:postgres@localhost:5433/PUSH2PROD")

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		logger.Error("create pg pool", "error", err)
		os.Exit(1)
	}
	defer pool.Close()

	embeddingProvider := embeddings.FromEnv()
	generator := generate.FromEnv()
	logger.Info("diagnosis providers ready",
		"embeddings", embeddingProvider.Name(),
		"generator", generator.Name())

	svc := &diagnosis.Service{Pool: pool, Embeddings: embeddingProvider, Generator: generator}
	s := &server{svc: svc, embedName: embeddingProvider.Name(), genName: generator.Name()}

	// Redis auto-diagnosis consumer (background goroutine). Redis down ho toh
	// bhi HTTP API chalti rahegi — manual diagnose endpoint independent hai.
	redisURL := envOr("REDIS_URL", "redis://localhost:6380")
	if redisClient, err := consumer.NewClient(redisURL); err != nil {
		logger.Warn("redis client unavailable, auto-diagnosis disabled", "error", err)
	} else {
		defer redisClient.Close()
		jobConsumer := consumer.New(redisClient, svc, logger)
		s.redisPing = jobConsumer.Ping
		go func() {
			if err := jobConsumer.Run(ctx); err != nil && ctx.Err() == nil {
				logger.Error("diagnosis consumer stopped", "error", err)
			}
		}()
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", s.handleHealth)
	mux.HandleFunc("POST /diagnosis/deployments/{id}/diagnose", s.handleDiagnose)
	mux.HandleFunc("GET /diagnosis/deployments/{id}", s.handleGetDiagnosis)
	mux.HandleFunc("POST /diagnosis/deployments/{id}/ingest", s.handleIngest)

	httpServer := &http.Server{
		Addr:              ":" + port,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(shutdownCtx)
	}()

	logger.Info("diagnosis-service (go) listening", "port", port)
	if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		logger.Error("server failed", "error", err)
		os.Exit(1)
	}
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]any{"status": "error", "message": message})
}

// requireUser checks x-user-id (injected by api-gateway after session auth).
func requireUser(w http.ResponseWriter, r *http.Request) (string, bool) {
	userID := r.Header.Get("x-user-id")
	if userID == "" {
		writeError(w, http.StatusUnauthorized, "Unauthorized")
		return "", false
	}
	return userID, true
}

func (s *server) requireOwnership(w http.ResponseWriter, r *http.Request, deploymentID, userID string) bool {
	owned, err := s.svc.AssertOwnership(r.Context(), deploymentID, userID)
	if err != nil {
		slog.Error("ownership check failed", "error", err)
		writeError(w, http.StatusInternalServerError, "Failed to verify deployment ownership")
		return false
	}
	if !owned {
		writeError(w, http.StatusNotFound, "Deployment not found or unauthorized")
		return false
	}
	return true
}

func (s *server) handleHealth(w http.ResponseWriter, r *http.Request) {
	dbStatus := "disconnected"
	pgvectorStatus := "missing"

	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()

	if err := s.svc.Pool.Ping(ctx); err == nil {
		dbStatus = "connected"
		var installed bool
		err := s.svc.Pool.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'vector')`).Scan(&installed)
		if err == nil && installed {
			pgvectorStatus = "installed"
		}
	} else {
		slog.Error("database health check failed", "error", err)
	}

	redisStatus := "unknown"
	if s.redisPing != nil {
		if err := s.redisPing(ctx); err == nil {
			redisStatus = "connected"
		} else {
			redisStatus = "disconnected"
		}
	}

	healthy := dbStatus == "connected" && pgvectorStatus == "installed"
	status := http.StatusOK
	label := "healthy"
	if !healthy {
		status = http.StatusInternalServerError
		label = "unhealthy"
	}

	writeJSON(w, status, map[string]any{
		"service": "diagnosis-service-go",
		"status":  label,
		"dependencies": map[string]string{
			"postgres": dbStatus,
			"pgvector": pgvectorStatus,
			"redis":    redisStatus,
		},
		"providers": map[string]string{
			"embeddings": s.embedName,
			"generator":  s.genName,
		},
		"timestamp": time.Now().UTC().Format(time.RFC3339),
	})
}

func (s *server) handleDiagnose(w http.ResponseWriter, r *http.Request) {
	userID, ok := requireUser(w, r)
	if !ok {
		return
	}
	deploymentID := r.PathValue("id")
	if !s.requireOwnership(w, r, deploymentID, userID) {
		return
	}

	topK := 8
	var body struct {
		TopK *int `json:"topK"`
	}
	// Body is optional — empty body means defaults.
	if err := json.NewDecoder(r.Body).Decode(&body); err == nil && body.TopK != nil {
		topK = *body.TopK
	}
	if topK < 1 || topK > 20 {
		writeError(w, http.StatusBadRequest, "topK must be between 1 and 20")
		return
	}

	record, err := s.svc.Diagnose(r.Context(), deploymentID, topK)
	if err != nil {
		slog.Error("diagnose failed", "deployment", deploymentID, "error", err)
		status := http.StatusUnprocessableEntity
		if errors.Is(err, diagnosis.ErrDeploymentNotFound) || errors.Is(err, diagnosis.ErrNoLogs) {
			status = http.StatusNotFound
		}
		writeError(w, status, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"status": "success", "diagnosis": record})
}

func (s *server) handleGetDiagnosis(w http.ResponseWriter, r *http.Request) {
	userID, ok := requireUser(w, r)
	if !ok {
		return
	}
	deploymentID := r.PathValue("id")
	if !s.requireOwnership(w, r, deploymentID, userID) {
		return
	}

	record, err := s.svc.GetDiagnosis(r.Context(), deploymentID)
	if errors.Is(err, diagnosis.ErrNoDiagnosis) {
		writeError(w, http.StatusNotFound, "No diagnosis generated yet for this deployment")
		return
	}
	if err != nil {
		slog.Error("get diagnosis failed", "error", err)
		writeError(w, http.StatusInternalServerError, "Failed to fetch diagnosis")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"status": "success", "diagnosis": record})
}

func (s *server) handleIngest(w http.ResponseWriter, r *http.Request) {
	userID, ok := requireUser(w, r)
	if !ok {
		return
	}
	deploymentID := r.PathValue("id")
	if !s.requireOwnership(w, r, deploymentID, userID) {
		return
	}

	count, err := s.svc.IngestDeploymentLogs(r.Context(), deploymentID)
	if err != nil {
		slog.Error("ingest failed", "error", err)
		writeError(w, http.StatusInternalServerError, "Failed to ingest deployment logs")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status": "success",
		"ingestion": map[string]any{
			"deploymentId": deploymentID,
			"chunkCount":   count,
			"provider":     s.embedName,
		},
	})
}
