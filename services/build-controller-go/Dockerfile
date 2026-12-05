################################################################################
# Build Controller (Go) — Dockerfile
#
# Redis Stream consumer that spawns ephemeral build-runner containers.
# Docker mode needs the docker CLI + host socket (sibling containers);
# Kubernetes mode uses the Job API and ignores the socket.
# Runner image does ca-certificates ke liye alpine base rakha hai.
#
# BUILD COMMAND:
#   docker build -t push2prod/build-controller-go services/build-controller-go
################################################################################

FROM golang:1.26-alpine AS builder
WORKDIR /app

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /build-controller ./cmd/controller

FROM alpine:3.20 AS runner
RUN apk add --no-cache ca-certificates docker-cli

COPY --from=builder /build-controller /build-controller

# Socket access ke liye root (TS version ke saath parity) — docker.sock
# mount hone par non-root user ko permission issues aate hain.
USER root

ENTRYPOINT ["/build-controller"]
