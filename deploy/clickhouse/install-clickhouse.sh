#!/usr/bin/env bash
# Staged installer for native Debian 13 clickhouse-server bound strictly to 127.0.0.1.
# Do NOT run automatically; review and supply CLIPROXY_OBS_PASSWORD at activation time.
set -euo pipefail

if [[ "${EUID}" -ne 0 ]]; then
  echo "Run as root on the target Debian 13 host." >&2
  exit 1
fi

if [[ -z "${CLIPROXY_OBS_PASSWORD:-}" ]]; then
  echo "CLIPROXY_OBS_PASSWORD must be set in the environment." >&2
  exit 1
fi

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PASS_HASH="$(printf '%s' "${CLIPROXY_OBS_PASSWORD}" | sha256sum | awk '{print $1}')"

apt-get update
apt-get install -y --no-install-recommends clickhouse-server clickhouse-client

install -d -m 0755 /etc/clickhouse-server/config.d /etc/clickhouse-server/users.d
install -m 0644 "${SCRIPT_DIR}/config.d/cliproxy-obs.xml" /etc/clickhouse-server/config.d/cliproxy-obs.xml

sed "s/PASSWORD_SHA256_PLACEHOLDER/${PASS_HASH}/g" \
  "${SCRIPT_DIR}/users.d/cliproxy-obs.xml" \
  > /etc/clickhouse-server/users.d/cliproxy-obs.xml
chown clickhouse:clickhouse /etc/clickhouse-server/users.d/cliproxy-obs.xml
chmod 0640 /etc/clickhouse-server/users.d/cliproxy-obs.xml

systemctl enable --now clickhouse-server
curl -fsS http://127.0.0.1:8123/ping
echo "ClickHouse installed and healthy on 127.0.0.1:8123"
