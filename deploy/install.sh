#!/bin/bash
# Install pve-gh-runners inside the (small) orchestrator container.
#   ./install.sh path/to/pve-gh-runners-binary
set -euo pipefail
BIN=${1:-./pve-gh-runners}
HERE=$(cd "$(dirname "$0")" && pwd)
usage() {
  cat >&2 <<EOF
usage: $0 path/to/pve-gh-runners

The argument is the pve-gh-runners program, not a config folder (this script
creates /etc/pve-gh-runners itself). Download it from the latest release:
  curl -fLo pve-gh-runners https://github.com/Philenst/pve-gh-runners/releases/latest/download/pve-gh-runners-linux-\$(dpkg --print-architecture)
  chmod +x pve-gh-runners
or build it: go build -trimpath -ldflags '-s -w' -o pve-gh-runners ./cmd/pve-gh-runners
EOF
  exit 2
}
[ -d "$BIN" ] && { echo "error: $BIN is a directory" >&2; usage; }
[ -f "$BIN" ] && [ -x "$BIN" ] || { echo "error: $BIN is not an executable file" >&2; usage; }
"$BIN" -version >/dev/null 2>&1 || { echo "error: $BIN does not run here (wrong file or architecture?)" >&2; usage; }

install -m 0755 "$BIN" /usr/local/bin/pve-gh-runners
id pve-gh-runners >/dev/null 2>&1 || useradd --system --no-create-home --shell /usr/sbin/nologin pve-gh-runners
install -d -m 0750 -o root -g pve-gh-runners /etc/pve-gh-runners
if [ ! -e /etc/pve-gh-runners/config.yaml ]; then
  install -m 0640 -o root -g pve-gh-runners "$HERE/../config.example.yaml" /etc/pve-gh-runners/config.yaml
  echo "edit /etc/pve-gh-runners/config.yaml, then: systemctl enable --now pve-gh-runners"
fi
install -m 0644 "$HERE/pve-gh-runners.service" /etc/systemd/system/pve-gh-runners.service
systemctl daemon-reload
echo "check your config with: runuser -u pve-gh-runners -- pve-gh-runners -config /etc/pve-gh-runners/config.yaml -check"

# The unit's sandboxing needs mount namespaces, which an unprivileged LXC only
# allows with features: nesting=1.
if [ "$(systemd-detect-virt -c 2>/dev/null)" = lxc ] && ! unshare -m true 2>/dev/null; then
  echo "WARNING: this container cannot create mount namespaces; enable nesting on the host:" >&2
  echo "         pct set <vmid> --features nesting=1   (then restart the container)" >&2
fi
