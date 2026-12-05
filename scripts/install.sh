#!/usr/bin/env bash
# Install pidux: daemon binary, pi extension, systemd user service.
set -euo pipefail
cd "$(dirname "$0")/.."

echo "==> building daemon"
(cd daemon && go build -o "$HOME/.local/bin/piduxd" ./cmd/piduxd)

echo "==> installing pi extension"
mkdir -p "$HOME/.pi/agent/extensions"
install -m 0644 extension/pidux.ts "$HOME/.pi/agent/extensions/pidux.ts"

echo "==> installing systemd user service"
mkdir -p "$HOME/.config/systemd/user"
install -m 0644 systemd/piduxd.service "$HOME/.config/systemd/user/piduxd.service"
systemctl --user daemon-reload
systemctl --user enable --now piduxd.service

TOKEN=$("$HOME/.local/bin/piduxd" token)
echo
echo "pidux installed."
echo "  webui:  http://127.0.0.1:8790/?token=$TOKEN"
echo "  token:  $TOKEN   (also in ~/.config/pidux/config.json)"
echo "  status: systemctl --user status piduxd"
