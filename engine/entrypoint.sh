#!/bin/sh
set -eu
mkdir -p "$PYTHONPATH"
if [ ! -e /config/configuration.yaml ]; then
    (umask 077; cp /usr/local/share/seenzus-gateway/configuration.yaml /config/configuration.yaml)
fi
exec "$@"
