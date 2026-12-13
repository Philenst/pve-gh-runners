#!/bin/bash
# Runs inside each ephemeral runner container at boot (ghr-bootstrap.service,
# as the unprivileged "runner" user). Fetches this container's one-time JIT
# config from pve-gh-runners and runs exactly one job. When this script exits,
# systemd powers the container off (SuccessAction/FailureAction=poweroff) and
# the orchestrator destroys it.
set -uo pipefail

URL=$(tr -d '[:space:]' < "${GHR_URL_FILE:-/etc/ghr/orchestrator-url}" 2>/dev/null)
URL=${URL%/}
[ -n "$URL" ] || { echo "ghr: /etc/ghr/orchestrator-url missing" >&2; exit 1; }

# The kernel hostname is the full name PVE was given (/etc/hostname may be cut).
HOST=${GHR_HOSTNAME:-$(cat /proc/sys/kernel/hostname)}

JIT=""
# ~5 minutes: DHCP may lag, and the orchestrator may still be finishing start-up.
for i in $(seq 1 "${GHR_ATTEMPTS:-60}"); do
  resp=$(curl -sS --max-time 30 -w '\n%{http_code}' "$URL/jit/$HOST" 2>/dev/null) || resp=$'\n000'
  code=${resp##*$'\n'}
  case "$code" in
    200) JIT=${resp%$'\n'*}; break ;;
    404|410) echo "ghr: orchestrator does not know this container (HTTP $code)" >&2; exit 1 ;;
    *) echo "ghr: attempt $i: HTTP $code, retrying" >&2; sleep "${GHR_RETRY_SLEEP:-5}" ;;
  esac
done
unset resp
[ -n "$JIT" ] || { echo "ghr: could not get a JIT config" >&2; exit 1; }

cd "${GHR_RUNNER_DIR:-/opt/actions-runner}" || exit 1
# Passed via the environment, not argv, so it does not show up in ps.
export ACTIONS_RUNNER_INPUT_JITCONFIG="$JIT"
unset JIT
./run.sh
echo "ghr: runner exited ($?)" >&2
exit 0
