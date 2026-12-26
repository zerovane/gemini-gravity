#!/usr/bin/env bash
set -euo pipefail

PURGE=false
if [[ "${1:-}" == "--purge" ]]; then
  PURGE=true
fi

PLIST_PATH="${HOME}/Library/LaunchAgents/com.gemini-gravity.daemon.plist"
BIN_PATH="${HOME}/.local/bin/gemini-gravity"
SHORT_BIN="${HOME}/.local/bin/ggrav"
DATA_DIR="${HOME}/.gemini-gravity"
FALLBACK_DIR="/tmp/gemini-gravity-$(id -u)"

echo "[1/3] Stopping launchd host-bridge daemon..."
launchctl bootout "gui/$(id -u)/com.gemini-gravity.daemon" 2>/dev/null || true
rm -f "${PLIST_PATH}" "${DATA_DIR}/run/bridge.sock"
rm -rf "${FALLBACK_DIR}"

echo "[2/3] Removing installed binaries..."
rm -f "${BIN_PATH}" "${SHORT_BIN}"

if [[ "${PURGE}" == "true" ]]; then
  echo "[3/3] Purging runtime directory ${DATA_DIR}..."
  rm -rf "${DATA_DIR}"
else
  echo "[3/3] Kept user config & snapshots at ${DATA_DIR} (pass --purge to remove)."
fi

echo "Uninstalled gemini-gravity cleanly."
