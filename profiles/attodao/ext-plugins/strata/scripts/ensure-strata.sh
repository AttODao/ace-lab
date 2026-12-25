#!/usr/bin/env bash
set -euo pipefail

STRATA_MODELS_URL="${STRATA_MODELS_URL:-https://strata.attodao.cc/v1/models}"
STRATA_WOL_URL="${STRATA_WOL_URL:-http://10.88.0.1:8781}"
STRATA_WAKE_DEADLINE_S="${STRATA_WAKE_DEADLINE_S:-165}"
STRATA_POLL_INTERVAL_S="${STRATA_POLL_INTERVAL_S:-5}"

probe_strata() {
  local timeout_s="${1:-5}"
  local -a auth_args=()
  if [ -n "${STRATA_API_KEY:-}" ]; then
    auth_args=(-H "Authorization: Bearer ${STRATA_API_KEY}")
  fi
  curl -fsS --max-time "${timeout_s}" "${auth_args[@]}" "${STRATA_MODELS_URL}" >/dev/null 2>&1
}

if [ "${1:-}" = "--check" ]; then
  exec bash -c '
    url="$1"
    if [ -n "${STRATA_API_KEY:-}" ]; then
      exec curl -fsS --max-time 5 -H "Authorization: Bearer ${STRATA_API_KEY}" "$url" >/dev/null
    else
      exec curl -fsS --max-time 5 "$url" >/dev/null
    fi
  ' _ "${STRATA_MODELS_URL}"
fi

# Fast path: already awake.
if probe_strata 5; then
  exit 0
fi

# Nudge WoL broker if configured, ignoring non-fatal nudge errors while polling.
if [ -n "${STRATA_WOL_URL}" ]; then
  curl -fsS -X POST --max-time 5 "${STRATA_WOL_URL}" >/dev/null 2>&1 || true
fi

deadline=$(( $(date +%s) + STRATA_WAKE_DEADLINE_S ))
while [ "$(date +%s)" -lt "${deadline}" ]; do
  sleep "${STRATA_POLL_INTERVAL_S}"
  if probe_strata 5; then
    exit 0
  fi
done

echo "ensure-strata: ${STRATA_MODELS_URL} unavailable after ${STRATA_WAKE_DEADLINE_S}s" >&2
exit 1
