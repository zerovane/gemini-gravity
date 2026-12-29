#!/usr/bin/env bash
set -euo pipefail

REPO_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
INSTALL_DIR="${HOME}/.local/bin"
BIN_PATH="${INSTALL_DIR}/gemini-gravity"
PLIST_DIR="${HOME}/Library/LaunchAgents"
PLIST_PATH="${PLIST_DIR}/com.gemini-gravity.daemon.plist"
LOG_DIR="${HOME}/.gemini-gravity/logs"
SERVICE_TARGET="gui/$(id -u)/com.gemini-gravity.daemon"

export PATH="/opt/homebrew/bin:/usr/local/bin:${PATH}"

if ! command -v go >/dev/null 2>&1; then
  echo "Error: Go is required to build gemini-gravity (brew install go)." >&2
  exit 1
fi

mkdir -p "${INSTALL_DIR}" "${PLIST_DIR}" "${LOG_DIR}"

echo "[1/4] Building gemini-gravity..."
TMP_BIN="${BIN_PATH}.tmp.$$"
CODE_VER="$(awk -F'"' '/var Version =/ {print $2; exit}' "${REPO_DIR}/internal/protocol/types.go")"
TAG_VER="$(cd "${REPO_DIR}" && git describe --tags --exact-match 2>/dev/null | sed 's/^v//' || true)"
BUILD_VER="${TAG_VER:-${CODE_VER:-0.4.1}}"
(cd "${REPO_DIR}" && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X gemini-gravity/internal/protocol.Version=${BUILD_VER}" -o "${TMP_BIN}" ./cmd/gemini-gravity)
chmod 755 "${TMP_BIN}"
xattr -cr "${TMP_BIN}" 2>/dev/null || true
SIGN_ID="$(security find-identity -v -p codesigning 2>/dev/null | awk '/Apple Development:/ {print $2; exit}' || true)"
if [[ -n "${SIGN_ID}" ]]; then
  codesign -s "${SIGN_ID}" -f -i "com.gemini-gravity.daemon" "${TMP_BIN}" 2>/dev/null || codesign -s - -f -i "com.gemini-gravity.daemon" "${TMP_BIN}"
else
  codesign -s - -f -i "com.gemini-gravity.daemon" "${TMP_BIN}" 2>/dev/null || true
fi
mv -f "${TMP_BIN}" "${BIN_PATH}"
ln -sf "${BIN_PATH}" "${INSTALL_DIR}/ggrav"

echo "[2/4] Updating macOS launchd host-bridge plist..."
TMP_PLIST="/tmp/com.gemini-gravity.daemon.plist.$$"
cat > "${TMP_PLIST}" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key>
  <string>com.gemini-gravity.daemon</string>
  <key>ProgramArguments</key>
  <array>
    <string>${BIN_PATH}</string>
    <string>daemon</string>
  </array>
  <key>RunAtLoad</key>
  <true/>
  <key>KeepAlive</key>
  <true/>
  <key>StandardOutPath</key>
  <string>${LOG_DIR}/daemon.out.log</string>
  <key>StandardErrorPath</key>
  <string>${LOG_DIR}/daemon.err.log</string>
</dict>
</plist>
EOF

echo "[3/4] Restarting host-bridge daemon (self-upgrade safe)..."
# Ignore SIGTERM/SIGHUP during daemon handoff so running install.sh inside gemini-gravity's own PTY never kills itself.
trap '' TERM HUP
if [[ -f "${PLIST_PATH}" ]] && cmp -s "${TMP_PLIST}" "${PLIST_PATH}" && launchctl print "${SERVICE_TARGET}" >/dev/null 2>&1; then
  rm -f "${TMP_PLIST}"
  launchctl kickstart -k "${SERVICE_TARGET}"
else
  mv -f "${TMP_PLIST}" "${PLIST_PATH}"
  launchctl bootout "${SERVICE_TARGET}" 2>/dev/null || true
  launchctl bootstrap "gui/$(id -u)" "${PLIST_PATH}"
fi
sleep 1
trap - TERM HUP

echo "[4/4] Running doctor check..."
"${BIN_PATH}" doctor

echo ""
echo "Done! Next steps in Gemini for macOS:"
echo "  1. Settings -> Connectors -> Custom Apps -> Local MCP"
echo "     Name:    gemini-gravity"
echo "     Command: ${BIN_PATH} --transport stdio"
echo "  2. Settings -> Skills -> Import ${REPO_DIR}/skills/gemini-gravity/SKILL.md"
