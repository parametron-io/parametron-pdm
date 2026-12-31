# syntax=docker/dockerfile:1
# Test-only MinIO container image for the runner image S3 integration tests.
FROM alpine:3.21@sha256:bc21487101ae47172509130ee1092cc273a831968d64b617776d1f69c81e42ab
ARG MINIO_BINARY_URL
ARG MINIO_BINARY_SHA256
RUN set -eu; \
    wget -q -O /usr/local/bin/minio "$MINIO_BINARY_URL"; \
    echo "$MINIO_BINARY_SHA256  /usr/local/bin/minio" | sha256sum -c -; \
    chmod 0755 /usr/local/bin/minio
ENTRYPOINT ["/usr/local/bin/minio"]
CMD ["server", "/data", "--address", ":9000", "--console-address", ":9001"]
