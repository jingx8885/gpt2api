#!/bin/sh

set -eu

mkdir -p /app/logs /app/storage/public
chown -R 65532:65532 /app/logs /app/storage 2>/dev/null || true

if [ "$(id -u)" = "0" ]; then
  exec su-exec 65532:65532 "$@"
fi

exec "$@"
