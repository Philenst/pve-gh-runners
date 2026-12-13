#!/bin/bash
# Create a least-privilege Proxmox user + API token for pve-gh-runners.
# Run as root on a Proxmox VE node.
#
#   ./create-pve-token.sh --pool ghrunners --template 9000 [--template 9001] [--storage local-lvm]
#
# The token gets full control only over guests in the pool (where every runner
# container is created: set `pool:` in each profile), and clone-only access to
# the templates. It cannot touch any other guest.
#
#   ./create-pve-token.sh --all-vms [--storage local-lvm]
#
# Grants control over ALL guests (/vms). Only for single-purpose clusters.
set -euo pipefail
POOL="" STORAGES=() USERID=ghrunners@pve TOKEN=orchestrator TEMPLATES=() ALL=0
while [ $# -gt 0 ]; do
  case "$1" in
    --pool) POOL=$2; shift 2 ;;
    --storage) STORAGES+=("$2"); shift 2 ;;
    --template) TEMPLATES+=("$2"); shift 2 ;;
    --user) USERID=$2; shift 2 ;;
    --token) TOKEN=$2; shift 2 ;;
    --all-vms) ALL=1; shift ;;
    -h|--help) sed -n '2,15p' "$0"; exit 0 ;;
    *) echo "unknown option $1" >&2; exit 2 ;;
  esac
done
if [ "$ALL" = 0 ] && { [ -z "$POOL" ] || [ ${#TEMPLATES[@]} -eq 0 ]; }; then
  echo "use --pool NAME --template VMID (recommended), or --all-vms" >&2; exit 2
fi
[ ${#STORAGES[@]} -gt 0 ] || STORAGES=(local-lvm)

role_set() { # name privs
  if pveum role list --output-format json | tr -d ' ' | grep -q "\"roleid\":\"$1\""; then
    pveum role modify "$1" --privs "$2"
  else
    pveum role add "$1" --privs "$2"
  fi
}
# VM.Config.Disk is only needed for profiles that set disk_size.
role_set GHRunners "VM.Allocate,VM.Clone,VM.Audit,VM.PowerMgmt,VM.Config.Disk,VM.Config.CPU,VM.Config.Memory,VM.Config.Network,VM.Config.Options,Datastore.AllocateSpace,Datastore.Audit,SDN.Use"
role_set GHRunnersTemplate "VM.Clone,VM.Audit"

pveum user list --output-format json | tr -d ' ' | grep -q "\"userid\":\"$USERID\"" \
  || pveum user add "$USERID" --comment "pve-gh-runners"

if [ "$ALL" = 1 ]; then
  echo "WARNING: granting control over every guest in the cluster (/vms)" >&2
  pveum acl modify /vms --users "$USERID" --roles GHRunners
else
  pveum pool list --output-format json | tr -d ' ' | grep -q "\"poolid\":\"$POOL\"" \
    || pveum pool add "$POOL" --comment "ephemeral GitHub runners"
  pveum acl modify "/pool/$POOL" --users "$USERID" --roles GHRunners
  for t in "${TEMPLATES[@]}"; do
    pveum acl modify "/vms/$t" --users "$USERID" --roles GHRunnersTemplate
  done
fi
for s in "${STORAGES[@]}"; do
  pveum acl modify "/storage/$s" --users "$USERID" --roles GHRunners
done
# SDN.Use is checked for every bridge in net0, plain Linux bridges included
# (/sdn/zones/localnetwork/<bridge>); granting on /sdn/zones covers all.
pveum acl modify /sdn/zones --users "$USERID" --roles GHRunners

echo "==> creating API token (privilege separation off: the token gets the user's permissions)"
pveum user token add "$USERID" "$TOKEN" --privsep 0 --output-format json
echo "put token_id: $USERID!$TOKEN and the 'value' above into the daemon's token file"
[ "$ALL" = 1 ] || echo "set 'pool: $POOL' in every profile"
