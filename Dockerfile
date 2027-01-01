# syntax=docker/dockerfile:1

FROM golang:1.26-alpine AS builder

ARG PDM_VERSION=dev
ARG PDM_COMMIT=unknown
ARG PDM_BUILT_AT=

WORKDIR /src

# Cache module downloads separately from the source tree.
COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build \
    -trimpath \
    -ldflags "-s -w -X parametron/internal/pdm/httpapi.Version=${PDM_VERSION} -X parametron/internal/pdm/httpapi.Commit=${PDM_COMMIT} -X parametron/internal/pdm/httpapi.BuiltAt=${PDM_BUILT_AT}" \
    -o /out/parametron-pdm \
    ./cmd/parametron-pdm

FROM alpine:3.21 AS runtime

RUN apk add --no-cache git ca-certificates tzdata \
    && addgroup -S -g 10001 parametron \
    && adduser -S -D -H -u 10001 -G parametron -h /data -s /sbin/nologin parametron \
    && mkdir -p /data /backups \
    && chown -R 10001:10001 /data /backups

COPY --from=builder --chown=10001:10001 /out/parametron-pdm /usr/local/bin/parametron-pdm
RUN chmod 0755 /usr/local/bin/parametron-pdm

ENV PDM_ADDR=:8080 \
    PDM_DATA_DIR=/data \
    PDM_DEPLOYMENT_MODE=single-node \
    PDM_RUNNER_LEGACY_TOKEN_ENABLED=false \
    TZ=UTC

USER 10001:10001

VOLUME ["/data", "/backups"]
EXPOSE 8080

HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD wget -q -O /dev/null http://127.0.0.1:8080/healthz || exit 1

ENTRYPOINT ["/usr/local/bin/parametron-pdm"]
