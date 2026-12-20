#!/usr/bin/env bash
set -euo pipefail

APP_DIR="${DCRD_APPDATA:-/var/data/decred}"
RPC_PORT="${DCR_RPC_PORT:-19561}"
RPC_USER="${DCR_USER:-thorchain}"
RPC_PASS="${DCR_PASSWORD:-password}"
CTL_PORT="${DCR_VOTER_CTL_PORT:-19562}"

mkdir -p "${APP_DIR}"

# Fresh mocknet regnet chains start from genesis so the chaingen auto-voter's
# deterministic ticket pool matches dcrd's chain state across restarts.
if [ "${DCR_RESET_ON_START:-true}" = "true" ]; then
  rm -rf "${APP_DIR}/data/regnet"
fi

dcrd \
  --regnet \
  --txindex \
  --appdata="${APP_DIR}" \
  --rpcuser="${RPC_USER}" \
  --rpcpass="${RPC_PASS}" \
  --rpclisten="0.0.0.0:${RPC_PORT}" \
  --altdnsnames=decred,decred-daemon,localhost \
  --nolisten \
  --debuglevel="${DCRD_DEBUG_LEVEL:-warn}" &
DCRD_PID=$!

cleanup() {
  kill -TERM "${DCRD_PID}" 2>/dev/null || true
  wait "${DCRD_PID}" 2>/dev/null || true
}
trap cleanup INT TERM EXIT

export DCRD_RPC_HOST="127.0.0.1:${RPC_PORT}"
export DCRD_RPC_USER="${RPC_USER}"
export DCRD_RPC_PASS="${RPC_PASS}"
export DCRD_RPC_CERT="${APP_DIR}/rpc.cert"
export DCR_VOTER_CTL_LISTEN="0.0.0.0:${CTL_PORT}"

regnet-voter &
VOTER_PID=$!

wait -n "${DCRD_PID}" "${VOTER_PID}"
