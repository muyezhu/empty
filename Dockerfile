# syntax=docker/dockerfile:1

FROM golang:1.24.3-alpine AS builder
WORKDIR /src

COPY go.mod ./
COPY cmd/ ./cmd/
COPY internal/ ./internal/

RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
    go build -trimpath -ldflags="-s -w" -o /out/mcp-policy-sidecar ./cmd/sidecar

FROM gcr.io/distroless/static-debian12:nonroot

# Enforce strict <64MB container memory budget via Go soft memory limit and GC target.
ENV GOMEMLIMIT=48MiB \
    GOGC=50 \
    PROXY_ADDR=:8080 \
    ADMIN_ADDR=:8081 \
    POLICY_POLL_INTERVAL=1s \
    POLICY_SYNC_TIMEOUT=2s \
    POLICY_MAX_RETRY_BACKOFF=1500ms

COPY --from=builder /out/mcp-policy-sidecar /usr/local/bin/mcp-policy-sidecar

EXPOSE 8080 8081
USER 65532:65532

ENTRYPOINT ["/usr/local/bin/mcp-policy-sidecar"]
