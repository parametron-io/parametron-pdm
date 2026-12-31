#!/bin/sh
set -eu
export PREFIX=/opt/freecad/usr
export PYTHONHOME=/opt/freecad/usr
export PYTHONPATH=/opt/parametron-freecad
export PATH=/usr/local/bin:/usr/bin:/bin
export SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt
export PYTHONDONTWRITEBYTECODE=1
exec /opt/freecad/usr/bin/python -m parametron_freecad.runtime.launcher "$@"
