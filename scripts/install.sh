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
systemctl --user enable piduxd.service
systemctl --user restart piduxd.service

TOKEN=$("$HOME/.local/bin/piduxd" token)
LAN_IP=$(ip -4 -o addr show scope global 2>/dev/null | awk '{print $4}' | cut -d/ -f1 | head -1)
echo
echo "pidux installed."
echo "  webui (local):  http://127.0.0.1:8790/?token=$TOKEN"
[ -n "$LAN_IP" ] && echo "  webui (network): http://$LAN_IP:8790/?token=$TOKEN"
echo "  token:          $TOKEN   (also in ~/.config/pidux/config.json)"
echo "  status: systemctl --user status piduxd"
echo "  Note: the daemon listens on all interfaces; the token is the only gate."
