#!/usr/bin/env bash
# Quickstart helper for running Multica + Omnigent 0.26 locally in fusion mode.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
MULTICA_ROOT="$(cd "${SCRIPT_DIR}/../../.." && pwd)"
OMNIGENT_ENDPOINT="${MULTICA_OMNIGENT_ENDPOINT:-http://127.0.0.1:6767}"

echo "[1/3] Probing Omnigent 0.26 server at ${OMNIGENT_ENDPOINT} ..."
if ! curl -fsS "${OMNIGENT_ENDPOINT}/v1/info" >/dev/null; then
  echo "ERROR: Omnigent server not reachable at ${OMNIGENT_ENDPOINT}"
  echo "Start Omnigent 0.26 first, e.g.:"
  echo "  cd ../omnigent && omnigent server --port 6767"
  exit 1
fi

echo "[2/3] Running live Omnigent 0.26 wire-protocol verification ..."
(
  cd "${MULTICA_ROOT}/server"
  go run ./cmd/omnigent-loadtest \
    --mode live \
    --endpoint "${OMNIGENT_ENDPOINT}" \
    --max-cost-usd "${MULTICA_OMNIGENT_MAX_COST_USD:-2.0}"
)

echo "[3/3] Starting Multica remote proxy daemon pointed at ${OMNIGENT_ENDPOINT} ..."
export MULTICA_OMNIGENT_ENDPOINT="${OMNIGENT_ENDPOINT}"
export MULTICA_MAX_CONCURRENT_TASKS="${MULTICA_MAX_CONCURRENT_TASKS:-100}"
export MULTICA_OMNIGENT_ARCHIVE_ON_COMPLETE="${MULTICA_OMNIGENT_ARCHIVE_ON_COMPLETE:-true}"
cd "${MULTICA_ROOT}/server"
exec go run ./cmd/multica daemon start --foreground
