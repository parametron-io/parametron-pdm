#!/bin/sh
set -eu
exec /usr/local/bin/parametron-runner \
  --job-user parametron-job \
  --work-dir /work \
  --engine-bin /usr/local/bin/parametron \
  --exit-on-name-not-found \
  "$@"
