#!/bin/sh
set -eu
mkdir -p "$PYTHONPATH"
if [ ! -e /config/configuration.yaml ]; then
    cp /usr/local/share/seenzus-gateway/configuration.yaml /config/configuration.yaml
fi
exec "$@"
