#!/usr/bin/env bash
set -euo pipefail

REPO_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
VERSION="${1:-v0.1.0}"
DIST_DIR="${REPO_DIR}/dist"

export PATH="/opt/homebrew/bin:/usr/local/bin:${PATH}"

rm -rf "${DIST_DIR}"
mkdir -p "${DIST_DIR}"

build_archive() {
  local arch="$1"
  local pkg_name="gemini-gravity-${VERSION}-darwin-${arch}"
  local stage_dir="${DIST_DIR}/${pkg_name}"
  mkdir -p "${stage_dir}/skills/gemini-gravity"

  echo "[build] darwin/${arch} -> ${pkg_name}"
  (cd "${REPO_DIR}" && CGO_ENABLED=0 GOOS=darwin GOARCH="${arch}" \
    go build -trimpath -ldflags="-s -w" -o "${stage_dir}/gemini-gravity" ./cmd/gemini-gravity)

  cp "${REPO_DIR}/LICENSE" "${stage_dir}/LICENSE"
  cp "${REPO_DIR}/README.md" "${stage_dir}/README.md"
  cp "${REPO_DIR}/README.zh-CN.md" "${stage_dir}/README.zh-CN.md"
  cp "${REPO_DIR}/skills/gemini-gravity/SKILL.md" "${stage_dir}/skills/gemini-gravity/SKILL.md"

  cat > "${stage_dir}/Install-Gemini-Gravity.command" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail

DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
INSTALL_DIR="${HOME}/.local/bin"
BIN_PATH="${INSTALL_DIR}/gemini-gravity"
PLIST_DIR="${HOME}/Library/LaunchAgents"
PLIST_PATH="${PLIST_DIR}/com.gemini-gravity.daemon.plist"
LOG_DIR="${HOME}/.gemini-gravity/logs"

mkdir -p "${INSTALL_DIR}" "${PLIST_DIR}" "${LOG_DIR}"
TMP_BIN="${BIN_PATH}.tmp.$$"
cp "${DIR}/gemini-gravity" "${TMP_BIN}"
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

cat > "${PLIST_PATH}" <<PLIST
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
PLIST

launchctl bootout "gui/$(id -u)/com.gemini-gravity.daemon" 2>/dev/null || true
launchctl bootstrap "gui/$(id -u)" "${PLIST_PATH}"
sleep 1

"${BIN_PATH}" doctor
echo ""
echo "Installed! Configure Local MCP in Gemini for macOS:"
echo "  Name:    gemini-gravity"
echo "  Command: ${BIN_PATH} --transport stdio"
EOF
  chmod +x "${stage_dir}/Install-Gemini-Gravity.command"

  cat > "${stage_dir}/Uninstall-Gemini-Gravity.command" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail

PLIST_PATH="${HOME}/Library/LaunchAgents/com.gemini-gravity.daemon.plist"
BIN_PATH="${HOME}/.local/bin/gemini-gravity"
SHORT_BIN="${HOME}/.local/bin/ggrav"
DATA_DIR="${HOME}/.gemini-gravity"

launchctl bootout "gui/$(id -u)/com.gemini-gravity.daemon" 2>/dev/null || true
rm -f "${PLIST_PATH}" "${DATA_DIR}/run/bridge.sock" "${BIN_PATH}" "${SHORT_BIN}"
echo "Uninstalled gemini-gravity daemon and binaries (kept config/snapshots in ${DATA_DIR})."
EOF
  chmod +x "${stage_dir}/Uninstall-Gemini-Gravity.command"

  (cd "${DIST_DIR}" && tar -czf "${pkg_name}.tar.gz" "${pkg_name}")
  rm -rf "${stage_dir}"
}

build_archive "arm64"
build_archive "amd64"

(cd "${DIST_DIR}" && shasum -a 256 *.tar.gz > checksums.txt)
ls -lh "${DIST_DIR}"
