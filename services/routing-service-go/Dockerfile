################################################################################
# Routing Service (Go) — Dockerfile
#
# Subdomain routing (<slug>.localhost:4002 → S3 artifacts), Redis-cached
# slug resolution. Multi-stage: golang builder → alpine runner.
#
# BUILD COMMAND:
#   docker build -t push2prod/routing-service-go services/routing-service-go
################################################################################

FROM golang:1.26-alpine AS builder
WORKDIR /app

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /routing-server ./cmd/server

FROM alpine:3.20 AS runner
RUN apk add --no-cache ca-certificates && \
    addgroup --system --gid 1001 appgroup && \
    adduser --system --uid 1001 --ingroup appgroup --no-create-home appuser

COPY --from=builder /routing-server /routing-server

USER appuser
EXPOSE 4002

ENTRYPOINT ["/routing-server"]
