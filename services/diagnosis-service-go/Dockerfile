################################################################################
# Diagnosis Service (Go) — Dockerfile
#
# Multi-stage: golang builder → alpine runner with ca-certificates
# (OpenAI/OpenAI-compatible HTTPS APIs ke liye certs chahiye hote hain).
# Final image size TS version se kaafi chhoti — single static binary.
#
# BUILD COMMAND:
#   docker build -t push2prod/diagnosis-service-go services/diagnosis-service-go
################################################################################

FROM golang:1.26-alpine AS builder
WORKDIR /app

# Dependencies pehle (layer cache): source change pe download repeat nahi hoga
COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /diagnosis-server ./cmd/server

FROM alpine:3.20 AS runner
RUN apk add --no-cache ca-certificates && \
    addgroup --system --gid 1001 appgroup && \
    adduser --system --uid 1001 --ingroup appgroup --no-create-home appuser

COPY --from=builder /diagnosis-server /diagnosis-server

USER appuser
EXPOSE 3003

ENTRYPOINT ["/diagnosis-server"]
