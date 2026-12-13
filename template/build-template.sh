#!/bin/bash
# Build the LXC template that pve-gh-runners clones for every job.
# Run as root on a Proxmox VE node.
#
# By default this builds GitHub's own `ubuntu-latest` image (Ubuntu 26.04) in an
# LXC container, trimmed to the tool groups in --groups: it runs the
# actions/runner-images provisioning scripts in the same order and with the
# same environment as GitHub's Packer template, plus the changes unprivileged
# LXC needs. The default groups take well under an hour and roughly 10 GB; --groups all
# (GitHub's complete image) takes 2-4 hours and ~70 GB.
# --minimal builds a small Ubuntu 26.04 template instead (runner, git, Docker,
# gh, Python) in a few minutes.
#
# Either way, jobs run as `runner` (uid/gid 1001, passwordless sudo, member of
# docker) with GitHub's /etc/environment, like on GitHub-hosted runners.
#
#   ./build-template.sh --vmid 9000 --orchestrator-url http://10.0.0.20:8081 [options]
#
# Options:
#   --vmid N              VMID for the template (required)
#   --orchestrator-url U  URL runner containers use to reach pve-gh-runners' runner_listen (required)
#   --groups LIST         tool groups to install, comma-separated, or "all" for GitHub's
#                         complete image (default: toolcache,dotnet,docker,compilers).
#                         Groups: toolcache (Python/PyPy/Node/Go/Ruby/CodeQL for setup-*),
#                         cloud (Azure/AWS/Google CLIs, Az PowerShell), dotnet, docker,
#                         compilers (clang, gcc, gfortran, cmake, ninja), android, haskell,
#                         swift, java (JDKs, Maven, Gradle, Kotlin), browsers (Chrome,
#                         Firefox, Edge, Selenium), languages (system Node, Python+pipx,
#                         Rust, PHP), services (MySQL, PostgreSQL, Apache, Nginx), devops
#                         (Podman, Kubernetes tools, Bazel, Packer, vcpkg, yq, Homebrew,
#                         Copilot CLI). Git, gh, PowerShell and the apt basics are always in.
#   --dotnet-versions V   .NET SDK channels, comma-separated, or "all" for GitHub's list
#                         (8.0,9.0,10.0,11.0) (default: 10.0)
#   --toolcache-tools LIST
#                         tool cache tools, comma-separated, or "all"
#                         (python, pypy, node, go, ruby, codeql; default: python,pypy,node,go)
#   --toolcache-versions latest|all
#                         tool cache: only the newest version of each tool (default), or
#                         GitHub's full set (Python 3.11-3.15, Node 22/24/26, Go 1.25-1.27, ...)
#   --minimal             small template instead of the GitHub image
#   --no-slim             keep docs, man pages and Docker's pre-pulled images (Dependabot,
#                         agentic workflows; ~5 GB, otherwise pulled by the jobs that use
#                         them). Caches and build leftovers are always removed and freed
#                         space is discarded.
#   --no-docker           with --minimal: skip Docker
#   --storage S           rootfs storage (default: local-lvm)
#   --disk GB             rootfs size in GB (default: 50; 100 with --groups all; 20 with --minimal)
#   --cores N             cores while building (default: 8, or 2 with --minimal)
#   --memory MB           memory while building (default: 16384, or 4096 with --minimal)
#   --bridge B            network bridge (default: vmbr0)
#   --vlan TAG            optional VLAN tag
#   --ostemplate T        e.g. local:vztmpl/ubuntu-26.04-standard_26.04-1_amd64.tar.zst
#                         (default: newest ubuntu-26.04 standard image, downloaded via pveam)
#   --tmpl-storage S      storage for downloaded OS images (default: local)
#   --images-ref REF      actions/runner-images commit, tag or branch (default: the tested pin below)
#   --github-token-file F GitHub token used only for api.github.com calls during the build
#                         (avoids the 60 requests/hour anonymous limit; removed afterwards)
#   --resume              continue a failed build of the same --vmid where it stopped
#                         (rolls back the failed step first when the storage supports
#                         snapshots: LVM-thin, ZFS, Ceph, ...)
#   --tag T               Proxmox tag; must match the daemon's `tag` (default: gh-runner)
#   --no-firewall         don't enable the PVE firewall on the template's NIC
#   --extra-packages "a b" extra apt packages to bake in
#   --runner-version V    actions/runner version (default: latest)
set -euo pipefail

# actions/runner-images commit this script was written and checked against.
IMAGES_PIN=c0ba054dfb3d1a8c4d74e4b0e854bf8b92173b09

VMID="" URL="" STORAGE=local-lvm DISK="" CORES="" MEMORY="" BRIDGE=vmbr0 VLAN="" OSTEMPLATE="" TMPL_STORAGE=local
MINIMAL=0 DOCKER=1 EXTRA="" RUNNER_VERSION="" TAG=gh-runner FIREWALL=1 RESUME=0 IMAGES_REF=$IMAGES_PIN TOKEN_FILE=""
DEFAULT_GROUPS=toolcache,dotnet,docker,compilers
ALL_GROUPS=toolcache,cloud,dotnet,docker,compilers,android,haskell,swift,java,browsers,languages,services,devops
GROUPS_ARG="" DOTNET_VERSIONS=10.0 SLIM=1 TOOLCACHE=latest TC_TOOLS=python,pypy,node,go
ALL_TC_TOOLS=python,pypy,node,go,ruby,codeql
HERE=$(cd "$(dirname "$0")" && pwd)
FULL=0
ARGS="$*"

while [ $# -gt 0 ]; do
  case "$1" in
    --vmid) VMID=$2; shift 2 ;;
    --orchestrator-url) URL=$2; shift 2 ;;
    --minimal) MINIMAL=1; shift ;;
    --no-docker) DOCKER=0; shift ;;
    --storage) STORAGE=$2; shift 2 ;;
    --disk) DISK=$2; shift 2 ;;
    --cores) CORES=$2; shift 2 ;;
    --memory) MEMORY=$2; shift 2 ;;
    --bridge) BRIDGE=$2; shift 2 ;;
    --vlan) VLAN=$2; shift 2 ;;
    --ostemplate) OSTEMPLATE=$2; shift 2 ;;
    --tmpl-storage) TMPL_STORAGE=$2; shift 2 ;;
    --images-ref) IMAGES_REF=$2; shift 2 ;;
    --github-token-file) TOKEN_FILE=$2; shift 2 ;;
    --resume) RESUME=1; shift ;;
    --tag) TAG=$2; shift 2 ;;
    --no-firewall) FIREWALL=0; shift ;;
    --extra-packages) EXTRA=$2; shift 2 ;;
    --runner-version) RUNNER_VERSION=${2#v}; shift 2 ;;
    --groups) GROUPS_ARG=$2; shift 2 ;;
    --no-slim) SLIM=0; shift ;;
    --toolcache-versions) TOOLCACHE=$2; shift 2 ;;
    --toolcache-tools) TC_TOOLS=$2; shift 2 ;;
    --dotnet-versions) DOTNET_VERSIONS=$2; shift 2 ;;
    -h|--help) sed -n '2,66p' "$0"; exit 0 ;;
    *) echo "unknown option $1" >&2; exit 2 ;;
  esac
done
die() { echo "error: $*" >&2; exit 2; }
[ -n "$VMID" ] && [ -n "$URL" ] || die "--vmid and --orchestrator-url are required"
command -v pct >/dev/null || die "run this on a Proxmox VE node"
[ "$DOCKER" = 1 ] || [ "$MINIMAL" = 1 ] || die "--no-docker needs --minimal (GitHub's image includes Docker)"
[ -z "$TOKEN_FILE" ] || [ -r "$TOKEN_FILE" ] || die "cannot read $TOKEN_FILE"
case "$IMAGES_REF" in *[!A-Za-z0-9._/-]*) die "invalid --images-ref" ;; esac
case "$DOTNET_VERSIONS" in all|[0-9]*) ;; *) die "invalid --dotnet-versions" ;; esac
case "$TOOLCACHE" in latest|all) ;; *) die "--toolcache-versions must be latest or all" ;; esac
[ "$TC_TOOLS" = all ] && TC_TOOLS=$ALL_TC_TOOLS
for t in ${TC_TOOLS//,/ }; do
  case ",$ALL_TC_TOOLS," in *",$t,"*) ;; *) die "unknown --toolcache-tools entry '$t' (known: $ALL_TC_TOOLS, or all)" ;; esac
done
case "$DOTNET_VERSIONS" in *[!0-9.,]*) [ "$DOTNET_VERSIONS" = all ] || die "invalid --dotnet-versions" ;; esac
# Validated again on --resume, where the saved selection is used.
check_groups() {
  local g
  [ "$1" = all ] && return 0
  for g in ${1//,/ }; do
    case ",$ALL_GROUPS," in *",$g,"*) ;; *) die "unknown group '$g' (known: $ALL_GROUPS, or all)" ;; esac
  done
}
[ -z "$GROUPS_ARG" ] || check_groups "$GROUPS_ARG"
if [ "$MINIMAL" = 1 ]; then : "${DISK:=20}" "${CORES:=2}" "${MEMORY:=4096}"
elif [ "$GROUPS_ARG" = all ]; then : "${DISK:=100}" "${CORES:=8}" "${MEMORY:=16384}"
else : "${DISK:=50}" "${CORES:=8}" "${MEMORY:=16384}"; fi

DARCH=$(dpkg --print-architecture)
case "$DARCH" in
  amd64) RARCH=x64 ;;
  arm64) RARCH=arm64; [ "$MINIMAL" = 1 ] || die "the full GitHub image is built for amd64 only; use --minimal" ;;
  *) die "unsupported architecture" ;;
esac

LOG=/var/log/pve-gh-runners-template-$VMID.log
exec > >(tee -a "$LOG") 2>&1
echo "==> $(date -Is) build-template.sh $ARGS (log: $LOG)"
TMPD=$(mktemp -d)
trap 'rm -rf "$TMPD"' EXIT

# The caller's locale (often forwarded by SSH) usually isn't generated in the
# container, and Python-based steps then fail with "unsupported locale
# setting". C.UTF-8 always exists; it is also what GitHub's runners use.
ct() { pct exec "$VMID" -- env -u LANGUAGE LANG=C.UTF-8 LC_ALL=C.UTF-8 DEBIAN_FRONTEND=noninteractive "$@" </dev/null; }
# Run a bash snippet as root in the container.
sh_ct() { ct bash -euo pipefail -c "$1"; }
# Write a small file into the container.
put() { printf '%s\n' "$2" > "$TMPD/put"; pct push "$VMID" "$TMPD/put" "$1" --perms "${3:-0644}"; }
done_mark() { ct test -f "/var/lib/ghr-build/$1.done"; }
mark() { ct touch "/var/lib/ghr-build/$1.done"; }

# Most upstream scripts cannot run twice, so a snapshot is taken before every
# step and --resume rolls a half-done step back before retrying it.
SNAP=1
snap_before() {
  [ "$SNAP" = 1 ] || return 0
  pct delsnapshot "$VMID" ghr_step >/dev/null 2>&1 || true
  if ! pct snapshot "$VMID" ghr_step --description "before $1" >/dev/null 2>&1; then
    SNAP=0
    echo "WARNING: storage cannot snapshot $VMID; --resume will re-run a failed step from its start, which may not work"
  fi
}

wait_ready() {
  local _
  for _ in $(seq 1 90); do
    if ct sh -c 'getent hosts archive.ubuntu.com >/dev/null' 2>/dev/null; then
      ct sh -c 'timeout 120 systemctl is-system-running --wait >/dev/null 2>&1 || true'
      return 0
    fi
    sleep 2
  done
  die "container $VMID has no network/DNS"
}
reboot_once() { # reboot_once NAME
  done_mark "$1" && return 0
  echo "==> $(date +%T) rebooting container"
  pct reboot "$VMID"; wait_ready; mark "$1"
}

# step NAME SNIPPET: run once (--resume skips it when already done), then make
# sure dpkg is consistent: upstream's apt wrapper hides install errors.
step() {
  local name=$1 snippet=$2
  if done_mark "$name"; then echo "==> $name: already done"; return 0; fi
  snap_before "$name"
  echo "==> $(date +%T) $name"
  sh_ct "$snippet"
  sh_ct 'out=$(dpkg --audit 2>&1); if [ -n "$out" ]; then echo "$out"; echo "dpkg reports broken packages" >&2; exit 1; fi'
  mark "$name"
}

# ---- container ---------------------------------------------------------------
if [ "$RESUME" = 1 ]; then
  pct status "$VMID" >/dev/null 2>&1 || die "--resume: container $VMID does not exist"
  if grep -q '^template: 1' "/etc/pve/lxc/$VMID.conf" 2>/dev/null; then die "--resume: $VMID is already a template"; fi
  if pct listsnapshot "$VMID" 2>/dev/null | grep -q ghr_step; then
    echo "==> rolling back to the snapshot taken before the unfinished step"
    pct stop "$VMID" >/dev/null 2>&1 || true
    pct rollback "$VMID" ghr_step
  fi
  pct status "$VMID" | grep -q running || pct start "$VMID"
  wait_ready
  RUNNER_VERSION=$(ct cat /var/lib/ghr-build/runner-version)
  IMAGES_REF=$(ct cat /var/lib/ghr-build/images-ref)
  # Options that shaped the container must match the original build.
  MINIMAL=$(ct cat /var/lib/ghr-build/mode)
  DOCKER=$(ct cat /var/lib/ghr-build/docker)
  EXTRA=$(ct cat /var/lib/ghr-build/extra)
  # Builds started before groups existed have no saved selection: use the options given.
  if ct test -f /var/lib/ghr-build/groups; then
    GROUPS_ARG=$(ct cat /var/lib/ghr-build/groups)
    DOTNET_VERSIONS=$(ct cat /var/lib/ghr-build/dotnet-versions)
  fi
  if ct test -f /var/lib/ghr-build/slim; then SLIM=$(ct cat /var/lib/ghr-build/slim); fi
  if ct test -f /var/lib/ghr-build/toolcache; then TOOLCACHE=$(ct cat /var/lib/ghr-build/toolcache); fi
  if ct test -f /var/lib/ghr-build/toolcache-tools; then TC_TOOLS=$(ct cat /var/lib/ghr-build/toolcache-tools); fi
else
  if pct status "$VMID" >/dev/null 2>&1; then die "VMID $VMID already exists (use --resume to continue a failed build)"; fi

  if [ -z "$OSTEMPLATE" ]; then
    pveam update >/dev/null
    IMG=$(pveam available --section system | awk '{print $2}' | grep -E "^ubuntu-26\.04-standard_.*_${DARCH}\." | sort -V | tail -1 || true)
    [ -n "$IMG" ] || die "no ubuntu-26.04 standard image found via pveam; pass --ostemplate"
    if ! pveam list "$TMPL_STORAGE" | grep -q "$IMG"; then pveam download "$TMPL_STORAGE" "$IMG"; fi
    OSTEMPLATE="$TMPL_STORAGE:vztmpl/$IMG"
  fi
  if [ -z "$RUNNER_VERSION" ]; then
    RUNNER_VERSION=$(curl -fsSL https://api.github.com/repos/actions/runner/releases/latest | sed -n 's/.*"tag_name": *"v\([^"]*\)".*/\1/p' | head -1)
    [ -n "$RUNNER_VERSION" ] || { echo "could not determine latest runner version" >&2; exit 1; }
  fi

  NET="name=eth0,bridge=$BRIDGE,ip=dhcp,ip6=auto"
  [ "$FIREWALL" = 1 ] && NET="$NET,firewall=1"
  [ -n "$VLAN" ] && NET="$NET,tag=$VLAN"
  FEATURES="nesting=1"
  [ "$DOCKER" = 1 ] && FEATURES="nesting=1,keyctl=1"
  KIND="GitHub ubuntu-26.04 image (runner-images $IMAGES_REF; groups ${GROUPS_ARG:-$DEFAULT_GROUPS}; .NET $DOTNET_VERSIONS; tool cache $TC_TOOLS, $TOOLCACHE)"
  [ "$MINIMAL" = 1 ] && KIND="minimal Ubuntu 26.04"

  echo "==> creating $VMID from $OSTEMPLATE: $KIND, actions/runner $RUNNER_VERSION"
  # onboot=0 and protection=0 are inherited by clones; both matter for cleanup.
  pct create "$VMID" "$OSTEMPLATE" \
    --hostname ghr-template --unprivileged 1 --features "$FEATURES" \
    --cores "$CORES" --memory "$MEMORY" --swap 0 --rootfs "$STORAGE:$DISK" --net0 "$NET" \
    --onboot 0 --protection 0 --tags "$TAG" \
    --description "pve-gh-runners template: $KIND, actions/runner $RUNNER_VERSION"
  pct start "$VMID"
  wait_ready
  ct mkdir -p /var/lib/ghr-build /var/tmp/ghr-build
  put /var/lib/ghr-build/runner-version "$RUNNER_VERSION"
  put /var/lib/ghr-build/images-ref "$IMAGES_REF"
  put /var/lib/ghr-build/mode "$MINIMAL"
  put /var/lib/ghr-build/docker "$DOCKER"
  put /var/lib/ghr-build/extra "$EXTRA"
  put /var/lib/ghr-build/groups "${GROUPS_ARG:-$DEFAULT_GROUPS}"
  put /var/lib/ghr-build/dotnet-versions "$DOTNET_VERSIONS"
  put /var/lib/ghr-build/slim "$SLIM"
  put /var/lib/ghr-build/toolcache "$TOOLCACHE"
  put /var/lib/ghr-build/toolcache-tools "$TC_TOOLS"
fi

if [ "$MINIMAL" = 0 ]; then
  # Kernel parameters are not namespaced: GitHub sets these in its VMs, here the
  # PVE host has to (they are read-only inside a container).
  warn_sysctl() {
    local v; v=$(sysctl -n "$1" 2>/dev/null || echo 0)
    [ "$v" "$2" "$3" ] || echo "WARNING: host $1=$v but GitHub's runners use $3. Set it on the PVE host (sysctl -w $1=$3, persisted in /etc/sysctl.d/)."
  }
  warn_sysctl fs.inotify.max_user_watches -ge 655360
  warn_sysctl fs.inotify.max_user_instances -ge 1280
  warn_sysctl vm.max_map_count -ge 262144
  warn_sysctl vm.mmap_rnd_bits -le 28
  warn_sysctl fs.aio-max-nr -ge 1048576
fi

# ---- base system (both modes) --------------------------------------------------
step base-system "$(cat <<'EOF'
export DEBIAN_FRONTEND=noninteractive
. /etc/os-release
# GitHub keeps /tmp on disk (upstream masks tmp.mount too); this also keeps
# big downloads out of the container's memory during the build.
systemctl mask tmp.mount
# deb822 sources with all components (upstream needs universe + multiverse).
if [ ! -f /etc/apt/sources.list.d/ubuntu.sources ]; then
  cat > /etc/apt/sources.list.d/ubuntu.sources <<SRC
Types: deb
URIs: http://archive.ubuntu.com/ubuntu/
Suites: $VERSION_CODENAME $VERSION_CODENAME-updates $VERSION_CODENAME-backports
Components: main restricted universe multiverse
Signed-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg

Types: deb
URIs: http://security.ubuntu.com/ubuntu/
Suites: $VERSION_CODENAME-security
Components: main restricted universe multiverse
Signed-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg
SRC
  if [ -f /etc/apt/sources.list ]; then : > /etc/apt/sources.list; fi
else
  sed -i -E 's/^Components:.*/Components: main restricted universe multiverse/' /etc/apt/sources.list.d/ubuntu.sources
fi
echo 'APT::Get::Assume-Yes "true";' > /etc/apt/apt.conf.d/90assumeyes
apt-get update
apt-get -y full-upgrade
apt-get install -y --no-install-recommends sudo lsb-release ca-certificates curl wget gnupg jq git \
  software-properties-common locales tzdata openssh-client
EOF
)"
reboot_once base-reboot

# Never prompt. Some upstream steps (e.g. configure-environment.sh's
# dpkg-reconfigure man-db) don't set DEBIAN_FRONTEND and rely on having no
# terminal; when this script runs in a terminal debconf would open a dialog.
# GitHub's image ends up with DEBIAN_FRONTEND=noninteractive too.
step noninteractive "echo 'debconf debconf/frontend select Noninteractive' | debconf-set-selections"
# Default locale for jobs, as on GitHub-hosted runners.
step locale "echo 'LANG=C.UTF-8' > /etc/default/locale"

if [ -n "$TOKEN_FILE" ]; then
  echo "==> installing build-time GitHub API token"
  ct mkdir -p /var/tmp/ghr-build
  pct push "$VMID" "$TOKEN_FILE" /var/tmp/ghr-build/token --perms 0644
  # Only api.github.com requests get the header (curl drops it on redirects to
  # other hosts). Both files are removed at the end of the build.
  put /usr/local/sbin/curl "$(cat <<'EOF'
#!/bin/sh
for a in "$@"; do
  case "$a" in https://api.github.com/*)
    exec /usr/bin/curl -H "Authorization: Bearer $(cat /var/tmp/ghr-build/token)" "$@" ;;
  esac
done
exec /usr/bin/curl "$@"
EOF
)" 0755
fi

if [ "$MINIMAL" = 0 ]; then
# ---- GitHub image ---------------------------------------------------------------
IG=/imagegeneration
H="HELPER_SCRIPTS=$IG/helpers"
I="INSTALLER_SCRIPT_FOLDER=$IG/installers"
D="DEBIAN_FRONTEND=noninteractive"
VER="IMAGE_VERSION=pve-$(date +%Y%m%d)"

# Every script build.ubuntu-26_04.pkr.hcl runs, in its order.
KNOWN="configure-apt-mock.sh install-ms-repos.sh configure-apt-sources.sh configure-apt.sh configure-limits.sh
configure-image-data.sh configure-environment.sh install-apt-vital.sh install-powershell.sh
Install-PowerShellModules.ps1 Install-PowerShellAzModules.ps1
install-actions-cache.sh install-apt-common.sh install-azcopy.sh install-azure-cli.sh install-azure-devops-cli.sh
install-bicep.sh install-apache.sh install-aws-tools.sh install-clang.sh install-swift.sh install-cmake.sh
install-codeql-bundle.sh install-awf.sh install-container-tools.sh install-dotnetcore-sdk.sh install-microsoft-edge.sh
install-gcc-compilers.sh install-firefox.sh install-gfortran.sh install-git.sh install-git-lfs.sh install-github-cli.sh
install-google-chrome.sh install-google-cloud-cli.sh install-haskell.sh install-java-tools.sh install-kubernetes-tools.sh
install-kotlin.sh install-mysql.sh install-nginx.sh install-nvm.sh install-nodejs.sh install-copilot-cli.sh
install-bazel.sh install-php.sh install-postgresql.sh install-ruby.sh install-rust.sh install-selenium.sh
install-packer.sh install-vcpkg.sh configure-dpkg.sh install-yq.sh install-android-sdk.sh install-pypy.sh
install-python.sh install-zstd.sh install-ninja.sh
install-docker.sh Install-Toolset.ps1 Configure-Toolset.ps1 install-pipx-packages.sh install-homebrew.sh
configure-snap.sh list-dpkg.sh cleanup.sh configure-system.sh post-build-validation.sh"
known_sorted() { echo "$KNOWN" | tr ' ' '\n' | sed '/^$/d' | sort -u; }

GROUPS_SEL=${GROUPS_ARG:-$DEFAULT_GROUPS}
[ "$GROUPS_SEL" = all ] && GROUPS_SEL=$ALL_GROUPS
check_groups "$GROUPS_SEL"
# Which group each optional script belongs to; scripts not listed always run.
declare -A GROUP_OF=()
for kv in \
  toolcache:install-codeql-bundle.sh toolcache:install-pypy.sh toolcache:install-ruby.sh \
  toolcache:Install-Toolset.ps1 toolcache:Configure-Toolset.ps1 \
  cloud:Install-PowerShellAzModules.ps1 cloud:install-azcopy.sh cloud:install-azure-cli.sh \
  cloud:install-azure-devops-cli.sh cloud:install-bicep.sh cloud:install-aws-tools.sh cloud:install-google-cloud-cli.sh \
  dotnet:install-dotnetcore-sdk.sh docker:install-docker.sh \
  compilers:install-clang.sh compilers:install-gcc-compilers.sh compilers:install-gfortran.sh \
  compilers:install-cmake.sh compilers:install-ninja.sh \
  android:install-android-sdk.sh haskell:install-haskell.sh swift:install-swift.sh \
  java:install-java-tools.sh java:install-kotlin.sh \
  browsers:install-microsoft-edge.sh browsers:install-firefox.sh browsers:install-google-chrome.sh browsers:install-selenium.sh \
  languages:install-rust.sh languages:install-php.sh languages:install-nvm.sh languages:install-nodejs.sh \
  languages:install-python.sh languages:install-pipx-packages.sh \
  services:install-apache.sh services:install-mysql.sh services:install-nginx.sh services:install-postgresql.sh \
  devops:install-container-tools.sh devops:install-kubernetes-tools.sh devops:install-bazel.sh devops:install-packer.sh \
  devops:install-vcpkg.sh devops:install-yq.sh devops:install-homebrew.sh devops:install-awf.sh devops:install-copilot-cli.sh
do GROUP_OF[${kv#*:}]=${kv%%:*}; done
wanted() { # wanted SCRIPT: is its group (and, for tool cache scripts, its tool) selected?
  local g=${GROUP_OF[$1]:-} t=""
  case "$1" in install-ruby.sh) t=ruby ;; install-codeql-bundle.sh) t=codeql ;; install-pypy.sh) t=pypy ;; esac
  if [ -n "$t" ]; then case ",$TC_TOOLS," in *",$t,"*) ;; *) return 1 ;; esac; fi
  [ -z "$g" ] && return 0
  case ",$GROUPS_SEL," in *",$g,"*) return 0 ;; esac
  return 1
}
FULL=0
[ "$GROUPS_SEL" = "$ALL_GROUPS" ] && [ "$DOTNET_VERSIONS" = all ] && [ "$TOOLCACHE" = all ] && [ "$TC_TOOLS" = "$ALL_TC_TOOLS" ] && FULL=1
echo "==> groups: $GROUPS_SEL; .NET: $DOTNET_VERSIONS; tool cache: $TC_TOOLS ($TOOLCACHE)"
MAIN_BATCH=$(echo "$KNOWN" | tr ' ' '\n' | sed -n '/^install-actions-cache.sh$/,/^install-ninja.sh$/p')

step fetch-runner-images "
rm -rf /var/tmp/ghr-build/src && mkdir -p /var/tmp/ghr-build/src
curl -fsSL https://codeload.github.com/actions/runner-images/tar.gz/$IMAGES_REF | tar xz -C /var/tmp/ghr-build/src --strip-components=1
"

# The steps below mirror one upstream version. Refuse a ref whose Packer
# template runs scripts this list doesn't know, or no longer runs ones it does.
UPSTREAM=$(ct grep -o 'scripts/build/[A-Za-z0-9_.-]*' /var/tmp/ghr-build/src/images/ubuntu/templates/build.ubuntu-26_04.pkr.hcl | sed 's|.*/||' | sort -u)
if [ "$UPSTREAM" != "$(known_sorted)" ]; then
  echo "runner-images $IMAGES_REF runs a different set of build scripts than this script knows (< here, > upstream):" >&2
  diff <(known_sorted) <(echo "$UPSTREAM") >&2 || true
  die "update the step list in build-template.sh, or use the default --images-ref"
fi

# Packer's file provisioners, then the changes unprivileged LXC needs. Each
# patch fails loudly if upstream changed the line it targets.
step layout "$(cat <<'EOF'
S=/var/tmp/ghr-build/src/images/ubuntu
IG=/imagegeneration
mkdir -p $IG && chmod 777 $IG
rm -rf $IG/helpers $IG/installers $IG/post-generation $IG/tests $IG/SoftwareReport
cp -r $S/scripts/helpers $IG/helpers
cp -r $S/scripts/build $IG/installers
cp -r $S/assets/post-gen $IG/post-generation
cp -r $S/scripts/tests $IG/tests
cp -r $S/scripts/docs-gen $IG/SoftwareReport
cp -r /var/tmp/ghr-build/src/helpers/software-report-base $IG/SoftwareReport/
cp $S/toolsets/toolset-2604.json $IG/installers/toolset.json
chmod +x $IG/installers/*.sh $IG/helpers/*.sh $IG/post-generation/*.sh

patch_once() { # file sed-expression marker-that-must-appear
  sed -i -E "$2" "$1"
  grep -q -- "$3" "$1" || { echo "LXC patch did not apply to $1; upstream changed" >&2; exit 1; }
}
# A container runs the host's kernel: no grub, no ext4 rootflags. Accept any rootfs.
patch_once $IG/installers/configure-environment.sh \
  's/^if \[\[ "\$root_fs_type" != "ext4" \]\]; then$/if false; then # pve-gh-runners: LXC/' 'pve-gh-runners: LXC'
printf '#!/bin/sh\nexit 0\n' > /usr/local/sbin/update-grub && chmod 755 /usr/local/sbin/update-grub
[ -f /etc/default/motd-news ] || echo ENABLED=1 > /etc/default/motd-news
# snapd cannot work in an unprivileged container (squashfs loop mounts).
patch_once $IG/installers/configure-snap.sh \
  's/^(systemctl restart snapd(\.socket)?|snap set .*)$/if command -v snap >\/dev\/null; then &; fi/' 'if command -v snap'
# Loading AppArmor policy from inside a container may be refused; the profile
# file itself is still installed.
patch_once $IG/installers/install-container-tools.sh \
  's/^( *apparmor_parser -r -W "\$pasta_profile")$/\1 || echo "pve-gh-runners: could not load the pasta AppArmor profile in LXC"/' 'pve-gh-runners: could not load'
# configure-apt-sources.sh copies the sources into cloud-init's templates.
mkdir -p /etc/cloud/templates
EOF
)"

# Packer runs each script as  sudo sh -c 'VARS script'.  sudo's pam_env loads
# /etc/environment, which later scripts rely on (AGENT_TOOLSDIRECTORY, PIPX_HOME...).
up() { # up "VARS" script...
  local vars="DEBIAN_FRONTEND=noninteractive $1" s; shift
  for s in "$@"; do
    if ! wanted "$s"; then
      case ",$GROUPS_SEL," in
        *",${GROUP_OF[$s]},"*) echo "==> $s: skipped (not in --toolcache-tools)" ;;
        *) echo "==> $s: skipped (group ${GROUP_OF[$s]} not selected)" ;;
      esac
      continue
    fi
    case "$s" in
      *.ps1) step "$s" "cd /var/tmp/ghr-build && sudo sh -c '$vars pwsh -f $IG/installers/$s'" ;;
      *)     step "$s" "cd /var/tmp/ghr-build && sudo sh -c '$vars $IG/installers/$s'" ;;
    esac
  done
}

up "" configure-apt-mock.sh
up "$H $D APT_SNAPSHOT_TIMESTAMP=" install-ms-repos.sh configure-apt-sources.sh configure-apt.sh
up "" configure-limits.sh
up "$H $VER IMAGEDATA_FILE=$IG/imagedata.json" configure-image-data.sh
up "$VER IMAGE_OS=ubuntu26 $H" configure-environment.sh
up "$D $H $I" install-apt-vital.sh
up "$H $I" install-powershell.sh Install-PowerShellModules.ps1 Install-PowerShellAzModules.ps1
if [ "$DOTNET_VERSIONS" != all ] && wanted install-dotnetcore-sdk.sh; then
  # The SDK script and its tests both read the channel list from toolset.json.
  step dotnet-versions "
jq --argjson v '$(printf '%s' "$DOTNET_VERSIONS" | sed 's/[^,][^,]*/"&"/g; s/^/[/; s/$/]/')' '.dotnet.versions = \$v' $IG/installers/toolset.json > $IG/installers/toolset.json.new
mv $IG/installers/toolset.json.new $IG/installers/toolset.json
jq -c .dotnet.versions $IG/installers/toolset.json
"
fi
if wanted Install-Toolset.ps1 && { [ "$TOOLCACHE" = latest ] || [ "$TC_TOOLS" != "$ALL_TC_TOOLS" ]; }; then
  # install-ruby/pypy/codeql, Install-Toolset, Configure-Toolset and the tool
  # cache tests all read toolset.json: drop unselected tools there, and with
  # "latest" keep the newest version of each (listed oldest first), pointing any
  # default at it.
  step toolcache-config "TC_TOOLS=$TC_TOOLS TOOLCACHE=$TOOLCACHE
$(cat <<'EOF'
t=/imagegeneration/installers/toolset.json
jq --arg keep "$TC_TOOLS" --arg latest "$TOOLCACHE" '
  ($keep | ascii_downcase | split(",")) as $k
  | .toolcache |= map(select((.name | ascii_downcase) as $n | $k | index($n)))
  | if $latest == "latest" then
      .toolcache |= map(if (.versions | length) > 1
        then .versions = [.versions[-1]] | (if has("default") then .default = .versions[0] else . end)
        else . end)
    else . end' $t > $t.new
mv $t.new $t
jq -c '.toolcache[] | {name, versions, default}' $t
EOF
)"
fi
# shellcheck disable=SC2086
up "$H $I $D" $MAIN_BATCH
up "$H $I" install-docker.sh Install-Toolset.ps1 Configure-Toolset.ps1 install-pipx-packages.sh

# Homebrew refuses to install as root. Like Packer, use an unprivileged build
# user with passwordless sudo; it is deleted before the template is finished.
if wanted install-homebrew.sh || [ "$FULL" = 1 ]; then
step build-user '
id packer >/dev/null 2>&1 || useradd -m -s /bin/bash packer
echo "packer ALL=(ALL) NOPASSWD:ALL" > /etc/sudoers.d/packer && chmod 440 /etc/sudoers.d/packer
'
fi
if wanted install-homebrew.sh; then
step install-homebrew.sh "cd /var/tmp/ghr-build && sudo -u packer -H sh -c '$H $D $I $IG/installers/install-homebrew.sh'"
else
  echo "==> install-homebrew.sh: skipped (group devops not selected)"
fi
up "$H" configure-snap.sh
up "" list-dpkg.sh
reboot_once final-reboot
up "" cleanup.sh

# GitHub's software report and test suite. Packer runs them over SSH, where
# pam_env sets PATH (and everything else) from /etc/environment; sudo would use
# secure_path instead, so load the file the way pam_env does.
done_mark report-and-tests || put /var/tmp/ghr-build/login-env "$(cat <<'EOF'
#!/bin/bash
while IFS= read -r line || [ -n "$line" ]; do
  case "$line" in ''|'#'*) continue ;; esac
  k=${line%%=*} v=${line#*=}
  case "$k" in *[!A-Za-z0-9_]*|'') continue ;; esac
  v=${v#\"}; v=${v%\"}
  export "$k=$v"
done < /etc/environment
exec "$@"
EOF
)" 0755
# Some tests cannot pass in a container (kernel parameters, ext4 rootflags), so
# failures are reported, not fatal. Trimmed images skip this: the report and the
# full suite expect every tool, and each script already ran its own tests.
if [ "$FULL" = 1 ]; then
step report-and-tests "
cd /var/tmp/ghr-build
sudo -u packer -H /var/tmp/ghr-build/login-env sh -c '$VER $I pwsh -File $IG/SoftwareReport/Generate-SoftwareReport.ps1 -OutputDirectory $IG' \
  || echo 'WARNING: the software report failed'
if ! sudo -u packer -H /var/tmp/ghr-build/login-env sh -c 'pwsh -File $IG/tests/RunAll-Tests.ps1 -OutputDirectory $IG' > $IG/tests.log 2>&1; then
  echo 'WARNING: some upstream tests failed (in LXC, expect the kernel parameter and rootflags tests). Failed:'
  grep -E '^ *\[-\]' $IG/tests.log | head -40 || true
  echo 'Full output: $IG/tests.log in the template'
fi
"
if ct test -f $IG/software-report.md; then
  pct pull "$VMID" $IG/software-report.md "./ubuntu2604-software-report-$VMID.md"
  echo "==> software report: $(pwd)/ubuntu2604-software-report-$VMID.md"
fi
else
  echo "==> software report and full test suite: skipped (trimmed image; each install script ran its own tests)"
fi

up "HELPER_SCRIPT_FOLDER=$IG/helpers $I IMAGE_FOLDER=$IG" configure-system.sh
up "$H" post-build-validation.sh

step remove-build-user '
loginctl terminate-user packer 2>/dev/null || true
pkill -u packer 2>/dev/null || true; sleep 2; pkill -9 -u packer 2>/dev/null || true
if id packer >/dev/null 2>&1; then userdel -r packer 2>/dev/null || userdel packer; fi
rm -rf /home/packer /etc/sudoers.d/packer
'

else
# ---- minimal ---------------------------------------------------------------------
step minimal-packages "$(cat <<'EOF'
export DEBIAN_FRONTEND=noninteractive
apt-get install -y --no-install-recommends build-essential unzip zip zstd xz-utils tar gzip rsync file \
  python3 python3-venv python3-pip pipx
# GitHub CLI
install -m 0755 -d /etc/apt/keyrings
curl -fsSL https://cli.github.com/packages/githubcli-archive-keyring.gpg -o /etc/apt/keyrings/githubcli-archive-keyring.gpg
chmod a+r /etc/apt/keyrings/githubcli-archive-keyring.gpg
echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/githubcli-archive-keyring.gpg] https://cli.github.com/packages stable main" > /etc/apt/sources.list.d/github-cli.list
apt-get update
apt-get install -y gh
# The variables GitHub's image sets, so setup-* actions use the tool cache.
mkdir -p /opt/hostedtoolcache && chmod 777 /opt/hostedtoolcache
for kv in ImageOS=ubuntu26 AGENT_TOOLSDIRECTORY=/opt/hostedtoolcache RUNNER_TOOL_CACHE=/opt/hostedtoolcache ACCEPT_EULA=Y; do
  if ! grep -q "^${kv%%=*}=" /etc/environment; then echo "$kv" >> /etc/environment; fi
done
EOF
)"
if [ "$DOCKER" = 1 ]; then
  step docker "$(cat <<'EOF'
export DEBIAN_FRONTEND=noninteractive
. /etc/os-release
install -m 0755 -d /etc/apt/keyrings
curl -fsSL "https://download.docker.com/linux/$ID/gpg" -o /etc/apt/keyrings/docker.asc
chmod a+r /etc/apt/keyrings/docker.asc
cat > /etc/apt/sources.list.d/docker.sources <<SRC
Types: deb
URIs: https://download.docker.com/linux/$ID
Suites: $VERSION_CODENAME
Components: stable
Architectures: $(dpkg --print-architecture)
Signed-By: /etc/apt/keyrings/docker.asc
SRC
apt-get update
apt-get install -y docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin
systemctl enable docker
systemctl restart docker
# Fail the build now, not in CI, if Docker cannot run containers in this LXC.
docker run --rm hello-world >/dev/null
docker rmi hello-world >/dev/null
docker info --format "storage driver: {{.Driver}}"
docker compose version
docker buildx version
EOF
)"
fi
fi

if [ -n "$EXTRA" ]; then
  step extra-packages "DEBIAN_FRONTEND=noninteractive apt-get install -y $EXTRA"
fi

# ---- runner user, like GitHub's: uid/gid 1001, sudo, docker ---------------------
# Created last so it gets the /etc/skel GitHub's scripts prepared, and is the
# last passwd entry (upstream's post-generation scripts look it up that way).
step runner-user "$(cat <<'EOF'
if ! id runner >/dev/null 2>&1; then
  if getent group 1001 >/dev/null; then echo "gid 1001 is taken: $(getent group 1001)" >&2; exit 1; fi
  if getent passwd 1001 >/dev/null; then echo "uid 1001 is taken: $(getent passwd 1001)" >&2; exit 1; fi
  groupadd -g 1001 runner
  useradd -m -u 1001 -g runner -s /bin/bash runner
fi
for g in adm users systemd-journal docker; do
  if getent group $g >/dev/null; then usermod -aG $g runner; fi
done
echo "runner ALL=(ALL) NOPASSWD:ALL" > /etc/sudoers.d/runner && chmod 440 /etc/sudoers.d/runner
if [ -d /home/linuxbrew ]; then chown -R runner:runner /home/linuxbrew; fi
if [ "$(tail -1 /etc/passwd | cut -d: -f1)" != runner ]; then echo "runner is not the last passwd entry" >&2; exit 1; fi
# What GitHub runs when a VM is provisioned ($HOME in /etc/environment, linger, logs).
if [ -d /opt/post-generation ]; then
  for s in /opt/post-generation/*.sh; do echo "post-generation: $s"; bash "$s"; done
fi
# A user manager for runner at boot, so jobs get /run/user/1001 like on GitHub.
loginctl enable-linger runner
id runner
EOF
)"

step actions-runner "
mkdir -p /opt/actions-runner && cd /opt/actions-runner
curl -fsSL -o runner.tgz https://github.com/actions/runner/releases/download/v$RUNNER_VERSION/actions-runner-linux-$RARCH-$RUNNER_VERSION.tar.gz
tar xzf runner.tgz && rm runner.tgz
./bin/installdependencies.sh
chown -R runner:runner /opt/actions-runner
"

echo "==> installing bootstrap"
ct mkdir -p /etc/ghr
pct push "$VMID" "$HERE/ghr-bootstrap.sh" /usr/local/sbin/ghr-bootstrap.sh --perms 0755
pct push "$VMID" "$HERE/ghr-bootstrap.service" /etc/systemd/system/ghr-bootstrap.service --perms 0644
put /etc/ghr/orchestrator-url "${URL%/}"

# ---- make the template small ------------------------------------------------------
# Linked clones share the template's blocks, so its size barely affects how fast
# runners start; it matters for disk use, full clones, migration and backups.
# Always: caches and build leftovers no job needs. With slimming (default, except
# for GitHub's complete image): docs/man pages, and Docker's pre-pulled images,
# which GitHub bakes in for Dependabot and agentic workflows; they are pulled on
# demand when a job needs them.
DO_SLIM=$SLIM
[ "$FULL" = 1 ] && DO_SLIM=0
step slim "DO_SLIM=$DO_SLIM
$(cat <<'EOF'
du0=$(df -Pm / | awk 'NR==2{print $3}')
export DEBIAN_FRONTEND=noninteractive
# Packages that do nothing in a container (the host's kernel is used).
pkgs=$(dpkg-query -W -f '${Package} ${Status}
' 'linux-image-*' 'linux-modules-*' 'linux-firmware*' 'linux-headers-*' 'grub-*' 2>/dev/null   | awk '$NF=="installed"{print $1}' || true)
if [ -n "$pkgs" ]; then echo "purging: $pkgs"; apt-get purge -y $pkgs; fi
apt-get clean
rm -f /var/cache/apt/*.bin
# Caches left by the build tools (as root and the build user).
rm -rf /root/.cache /root/.npm /root/.nuget /root/.dotnet /root/.local/share/NuGet /root/.azure /root/.gnupg   /root/.cargo/registry /root/go/pkg /root/.gradle /root/.m2 /root/.wget-hsts /root/.pwsh   /home/runner/.cache /var/cache/man /var/crash/* /var/backups/*.gz   /usr/local/share/.cache /var/lib/docker/tmp/*
if command -v docker >/dev/null && systemctl is-active --quiet docker; then
  docker builder prune -af >/dev/null || true
  if [ "$DO_SLIM" = 1 ]; then
    docker image prune -af
    docker system df
  fi
fi
if [ "$DO_SLIM" = 1 ]; then
  # Docs and man pages already installed (copyright files stay). Packages a job
  # installs later keep theirs, as on GitHub; clones are thrown away anyway.
  # groff and lintian data are programs' runtime files, not docs: kept.
  find /usr/share/doc -depth ! -type d ! -name copyright -delete 2>/dev/null || true
  find /usr/share/doc -depth -type d -empty -delete 2>/dev/null || true
  rm -rf /usr/share/man/* /usr/share/info/*
fi
du1=$(df -Pm / | awk 'NR==2{print $3}')
echo "slimming freed $((du0 - du1)) MB; used now: $du1 MB"
EOF
)"

step finalize "$(cat <<'EOF'
systemctl enable ghr-bootstrap.service
# The hostname carries a one-time token: do not send it in DHCP requests.
# Ubuntu uses systemd-networkd; PVE rewrites eth0.network on start, so use a drop-in.
mkdir -p /etc/systemd/network/eth0.network.d
printf '[DHCPv4]\nSendHostname=no\n\n[DHCPv6]\nSendHostname=no\n' > /etc/systemd/network/eth0.network.d/90-ghr-no-hostname.conf
if [ -f /etc/dhcp/dhclient.conf ]; then sed -i '/send host-name/d' /etc/dhcp/dhclient.conf; fi
# Nothing should be listening in a CI container.
systemctl disable --now ssh.service ssh.socket postfix.service 2>/dev/null || true
# Build leftovers (including the build-time GitHub token). Package lists stay,
# as on GitHub's image (jobs often `apt-get install` without `apt-get update`).
rm -f /usr/local/sbin/update-grub /usr/local/sbin/curl
rm -rf /var/tmp/ghr-build
apt-get clean
rm -rf /tmp/* /var/tmp/*
rm -f /etc/ssh/ssh_host_*
# PVE also clears machine-id on every clone; do it here too.
truncate -s 0 /etc/machine-id
rm -f /var/lib/dbus/machine-id && ln -s /etc/machine-id /var/lib/dbus/machine-id
rm -f /root/.bash_history /home/runner/.bash_history
# Never leave runner registration files in the template.
rm -rf /opt/actions-runner/.runner /opt/actions-runner/.credentials* /opt/actions-runner/_diag/*
journalctl --rotate --vacuum-time=1s >/dev/null 2>&1 || true
EOF
)"
pct delsnapshot "$VMID" ghr_step >/dev/null 2>&1 || true
ct rm -rf /var/lib/ghr-build

# Thin storage (LVM-thin, Ceph, raw files) keeps deleted files' blocks allocated
# until they are discarded. Needs the snapshot gone first, or nothing is freed.
# ZFS frees space by itself.
echo "==> discarding unused blocks"
pct fstrim "$VMID" 2>&1 || echo "(fstrim not supported on this storage; nothing to do)"
ct df -h /

pct shutdown "$VMID" --timeout 120 || pct stop "$VMID"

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
echo "==> $(date -Is) template $VMID ready (actions/runner $RUNNER_VERSION)"
