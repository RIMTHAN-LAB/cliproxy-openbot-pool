#!/bin/sh
# Writes /data/config.yaml from the template and the environment on every start.
# Signed-in accounts live in /data/auths and are kept.
set -eu
: "${MANAGEMENT_PASSWORD:?MANAGEMENT_PASSWORD is required}"
: "${CLIPROXY_API_KEY:?CLIPROXY_API_KEY is required}"
mkdir -p /data/auths
umask 077
sed "s|__CLIPROXY_API_KEY__|${CLIPROXY_API_KEY}|" /CLIProxyAPI/config.template.yaml > /data/config.yaml
exec /CLIProxyAPI/CLIProxyAPI -config /data/config.yaml
