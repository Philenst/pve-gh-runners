#!/bin/bash
# Build the LXC template that pve-gh-runners clones for every job.
# Run as root on a Proxmox VE node.
#
#   ./build-template.sh --vmid 9000 --orchestrator-url http://10.0.0.20:8081 [options]
#
# Options:
#   --vmid N              VMID for the template (required)
#   --orchestrator-url U  URL runner containers use to reach pve-gh-runners' runner_listen (required)
#   --storage S           rootfs storage (default: local-lvm)
#   --disk GB             rootfs size in GB (default: 16)
#   --bridge B            network bridge (default: vmbr0)
#   --vlan TAG            optional VLAN tag
#   --ostemplate T        e.g. local:vztmpl/debian-13-standard_13.1-2_amd64.tar.zst
#                         (default: newest debian-13 standard image, downloaded via pveam)
#   --tmpl-storage S      storage for downloaded OS images (default: local)
#   --docker              install Docker Engine (enables nesting + keyctl)
#   --tag T               Proxmox tag; must match the daemon's `tag` (default: gh-runner)
#   --no-firewall         don't enable the PVE firewall on the template's NIC
#   --extra-packages "a b" extra apt packages to bake in
#   --runner-version V    actions/runner version (default: latest)
set -euo pipefail

VMID="" URL="" STORAGE=local-lvm DISK=16 BRIDGE=vmbr0 VLAN="" OSTEMPLATE="" TMPL_STORAGE=local
DOCKER=0 EXTRA="" RUNNER_VERSION="" TAG=gh-runner FIREWALL=1
HERE=$(cd "$(dirname "$0")" && pwd)

while [ $# -gt 0 ]; do
  case "$1" in
    --vmid) VMID=$2; shift 2 ;;
    --orchestrator-url) URL=$2; shift 2 ;;
    --storage) STORAGE=$2; shift 2 ;;
    --disk) DISK=$2; shift 2 ;;
    --bridge) BRIDGE=$2; shift 2 ;;
    --vlan) VLAN=$2; shift 2 ;;
    --ostemplate) OSTEMPLATE=$2; shift 2 ;;
    --tmpl-storage) TMPL_STORAGE=$2; shift 2 ;;
    --docker) DOCKER=1; shift ;;
    --tag) TAG=$2; shift 2 ;;
    --no-firewall) FIREWALL=0; shift ;;
    --extra-packages) EXTRA=$2; shift 2 ;;
    --runner-version) RUNNER_VERSION=${2#v}; shift 2 ;;
    -h|--help) sed -n '2,24p' "$0"; exit 0 ;;
    *) echo "unknown option $1" >&2; exit 2 ;;
  esac
done
[ -n "$VMID" ] && [ -n "$URL" ] || { echo "--vmid and --orchestrator-url are required" >&2; exit 2; }
command -v pct >/dev/null || { echo "run this on a Proxmox VE node" >&2; exit 2; }
if pct status "$VMID" >/dev/null 2>&1; then echo "VMID $VMID already exists" >&2; exit 2; fi

DARCH=$(dpkg --print-architecture)
case "$DARCH" in
  amd64) RARCH=x64 ;;
  arm64) RARCH=arm64 ;;
  *) echo "unsupported architecture" >&2; exit 2 ;;
esac

if [ -z "$OSTEMPLATE" ]; then
  pveam update >/dev/null
  IMG=$(pveam available --section system | awk '{print $2}' | grep -E "^debian-13-standard_.*_${DARCH}\." | sort -V | tail -1)
  [ -n "$IMG" ] || { echo "no debian-13 image found via pveam; pass --ostemplate" >&2; exit 2; }
  if ! pveam list "$TMPL_STORAGE" | grep -q "$IMG"; then pveam download "$TMPL_STORAGE" "$IMG"; fi
  OSTEMPLATE="$TMPL_STORAGE:vztmpl/$IMG"
fi

if [ -z "$RUNNER_VERSION" ]; then
  RUNNER_VERSION=$(curl -fsSL https://api.github.com/repos/actions/runner/releases/latest | sed -n 's/.*"tag_name": *"v\([^"]*\)".*/\1/p' | head -1)
  [ -n "$RUNNER_VERSION" ] || { echo "could not determine latest runner version" >&2; exit 1; }
fi
echo "==> building template $VMID from $OSTEMPLATE, actions/runner $RUNNER_VERSION"

NET="name=eth0,bridge=$BRIDGE,ip=dhcp,ip6=auto"
[ "$FIREWALL" = 1 ] && NET="$NET,firewall=1"
[ -n "$VLAN" ] && NET="$NET,tag=$VLAN"
FEATURES="nesting=1"
[ "$DOCKER" = 1 ] && FEATURES="nesting=1,keyctl=1"

# onboot=0 and protection=0 are inherited by clones; both matter for cleanup.
pct create "$VMID" "$OSTEMPLATE" \
  --hostname ghr-template --unprivileged 1 --features "$FEATURES" \
  --cores 2 --memory 4096 --swap 0 --rootfs "$STORAGE:$DISK" --net0 "$NET" \
  --onboot 0 --protection 0 --tags "$TAG" --description "pve-gh-runners template (actions/runner $RUNNER_VERSION)"
pct start "$VMID"

echo "==> waiting for network"
for i in $(seq 1 60); do
  pct exec "$VMID" -- sh -c 'getent hosts deb.debian.org >/dev/null' && break
  sleep 2
done

pct exec "$VMID" -- bash -euxc "
export DEBIAN_FRONTEND=noninteractive
apt-get update
apt-get -y full-upgrade
apt-get install -y --no-install-recommends ca-certificates curl git jq sudo tar gzip unzip zstd xz-utils build-essential $EXTRA
id runner >/dev/null 2>&1 || useradd -m -s /bin/bash runner
echo 'runner ALL=(ALL) NOPASSWD:ALL' > /etc/sudoers.d/runner && chmod 440 /etc/sudoers.d/runner
mkdir -p /opt/actions-runner && cd /opt/actions-runner
curl -fsSL -o runner.tgz https://github.com/actions/runner/releases/download/v$RUNNER_VERSION/actions-runner-linux-$RARCH-$RUNNER_VERSION.tar.gz
tar xzf runner.tgz && rm runner.tgz
./bin/installdependencies.sh
chown -R runner:runner /opt/actions-runner
"

if [ "$DOCKER" = 1 ]; then
  pct exec "$VMID" -- bash -euxc '
export DEBIAN_FRONTEND=noninteractive
curl -fsSL https://get.docker.com | sh
usermod -aG docker runner
systemctl enable docker
'
fi

echo "==> installing bootstrap"
pct exec "$VMID" -- mkdir -p /etc/ghr
pct push "$VMID" "$HERE/ghr-bootstrap.sh" /usr/local/sbin/ghr-bootstrap.sh --perms 0755
pct push "$VMID" "$HERE/ghr-bootstrap.service" /etc/systemd/system/ghr-bootstrap.service --perms 0644
printf '%s\n' "${URL%/}" > "/tmp/ghr-url.$$"
pct push "$VMID" "/tmp/ghr-url.$$" /etc/ghr/orchestrator-url --perms 0644
rm -f "/tmp/ghr-url.$$"

pct exec "$VMID" -- bash -euxc '
systemctl enable ghr-bootstrap.service
# The hostname carries a one-time token: do not broadcast it in DHCP requests.
if [ -f /etc/dhcp/dhclient.conf ]; then sed -i "/send host-name/d" /etc/dhcp/dhclient.conf; fi
if [ -f /etc/dhcpcd.conf ]; then sed -i "s/^hostname/#hostname/" /etc/dhcpcd.conf; fi
# Nothing should be listening in a CI container.
systemctl disable --now ssh.service ssh.socket postfix.service 2>/dev/null || true
apt-get clean
rm -rf /var/lib/apt/lists/* /tmp/* /var/tmp/*
rm -f /etc/ssh/ssh_host_*
# PVE also clears machine-id on every clone; do it here too.
truncate -s 0 /etc/machine-id
rm -f /var/lib/dbus/machine-id && ln -s /etc/machine-id /var/lib/dbus/machine-id
rm -f /root/.bash_history /home/runner/.bash_history
# Never leave runner registration files in the template.
rm -rf /opt/actions-runner/.runner /opt/actions-runner/.credentials* /opt/actions-runner/_diag/*
journalctl --rotate --vacuum-time=1s >/dev/null 2>&1 || true
'

pct shutdown "$VMID" --timeout 60 || pct stop "$VMID"

if [ "$FIREWALL" = 1 ]; then
  # Clones copy this. It only takes effect when the datacenter firewall is enabled.
  # Nothing may connect *into* a runner; macfilter stops MAC spoofing on the bridge.
  cat > "/etc/pve/firewall/$VMID.fw" <<FW
[OPTIONS]
enable: 1
policy_in: DROP
macfilter: 1
FW
fi
pct template "$VMID"
echo "==> template $VMID ready (actions/runner $RUNNER_VERSION)"
