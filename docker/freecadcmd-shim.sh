#!/bin/sh
set -eu
export PREFIX=/opt/freecad/usr
export PYTHONHOME=/opt/freecad/usr
export PATH_TO_FREECAD_LIBDIR=/opt/freecad/usr/lib
export SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt
exec /opt/freecad/usr/bin/freecadcmd "$@"
