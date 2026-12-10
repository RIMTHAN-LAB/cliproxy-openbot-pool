#!/bin/sh
# Writes /data/config.yaml on the first start; later edits made in the panel are kept.
set -eu
: "${MANAGEMENT_PASSWORD:?MANAGEMENT_PASSWORD is required}"
mkdir -p /data/auths
if [ ! -f /data/config.yaml ]; then
  : "${CLIPROXY_API_KEY:?CLIPROXY_API_KEY is required}"
  umask 077
  sed "s|__CLIPROXY_API_KEY__|${CLIPROXY_API_KEY}|" /CLIProxyAPI/config.template.yaml > /data/config.yaml
fi
exec /CLIProxyAPI/CLIProxyAPI -config /data/config.yaml
