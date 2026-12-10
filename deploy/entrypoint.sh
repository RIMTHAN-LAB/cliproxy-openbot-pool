#!/bin/sh
# Writes /data/config.yaml on the first start; later edits made in the panel are kept.
set -u
echo "entrypoint: mgmt=${MANAGEMENT_PASSWORD:+set} client=${CLIPROXY_API_KEY:+set}"
mkdir -p /data/auths
if [ ! -f /data/config.yaml ]; then
  umask 077
  sed "s|__CLIPROXY_API_KEY__|${CLIPROXY_API_KEY:-}|" /CLIProxyAPI/config.template.yaml > /data/config.yaml
fi
ls -la /CLIProxyAPI /CLIProxyAPI/plugins
/CLIProxyAPI/CLIProxyAPI -config /data/config.yaml
echo "entrypoint: server exited with $?"
sleep 600
