#!/usr/bin/env bash
set -euo pipefail

STRATA_URL="${STRATA_URL:-${STRATA_MODELS_URL:-https://strata.attodao.cc/v1/models}}"
OFFLOAD_BROKER_URL="${OFFLOAD_BROKER_URL:-${STRATA_WOL_URL:-http://10.88.0.1:8781}}"
STRATA_WAKE_DEADLINE_S="${STRATA_WAKE_DEADLINE_S:-165}"
STRATA_POLL_INTERVAL_S="${STRATA_POLL_INTERVAL_S:-5}"

probe_strata() {
  local timeout_s="${1:-5}"
  if [ -n "${STRATA_API_KEY:-}" ]; then
    printf 'header = "Authorization: Bearer %s"\n' "${STRATA_API_KEY}" | \
      curl -fsS --max-time "${timeout_s}" -K - "${STRATA_URL}" >/dev/null 2>&1
  else
    curl -fsS --max-time "${timeout_s}" "${STRATA_URL}" >/dev/null 2>&1
  fi
}

if [ "${1:-}" = "--check" ]; then
  if probe_strata 5; then
    exit 0
  else
    exit $?
  fi
fi

# Fast path: already awake.
if probe_strata 5; then
  exit 0
fi

# Nudge WoL broker if configured, ignoring non-fatal nudge errors while polling.
if [ -n "${OFFLOAD_BROKER_URL}" ]; then
  wol_url="${OFFLOAD_BROKER_URL%/}/v1/leases"
  curl -fsS -X POST --max-time 5 \
    -H "Content-Type: application/json" \
    -d '{"kind":"strata","wake":true}' \
    "${wol_url}" >/dev/null 2>&1 || true
fi

deadline=$(( $(date +%s) + STRATA_WAKE_DEADLINE_S ))
while [ "$(date +%s)" -lt "${deadline}" ]; do
  sleep "${STRATA_POLL_INTERVAL_S}"
  if probe_strata 5; then
    exit 0
  fi
done

echo "ensure-strata: ${STRATA_URL} unavailable after ${STRATA_WAKE_DEADLINE_S}s" >&2
exit 1
