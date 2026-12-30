# pve-gh-runners

Ephemeral GitHub Actions self-hosted runners on Proxmox VE. Every job runs in its own fresh LXC container, which is destroyed afterwards.

A small daemon, meant to run in its own small LXC container, receives GitHub `workflow_job` webhooks. You can also have it poll instead. For each queued job that matches a profile it:

1. clones an LXC **template** through the Proxmox API (linked clone, so it takes seconds)
2. registers a **just-in-time (JIT) runner** with GitHub. JIT runners take exactly one job and need no `config.sh`.
3. sets cores, memory and tags, then starts the container
4. hands the container its JIT config **once**, over a LAN-only HTTP endpoint

The container runs one job and powers itself off. The daemon then destroys it.

It also cleans up after itself:
- containers that never fetch their config are destroyed, and the job is queued again
- runners that sit idle are removed, for example when their job was cancelled while queued
- containers past `max_lifetime` are destroyed
- offline GitHub runner registrations that look like ours are deleted

On startup it adopts the containers it already has.

It is one static Go binary with a single dependency (yaml.v3) and needs no database. A small state file keeps queued jobs and unclaimed configs across restarts.

```
GitHub ──webhook──▶ :8080 /webhook ┐
                                    │  pve-gh-runners ──API──▶ Proxmox VE (clone/config/start/destroy)
runner CT ──GET /jit/<hostname>──▶ :8081 (LAN only)        ──API──▶ GitHub (JIT config, runner cleanup)
```

## Requirements

- Proxmox VE 8.x or 9.x. PVE ≥ 8.1 is needed for `verify_source_ip`, which uses the container `interfaces` endpoint.
- Template storage that supports linked clones: **LVM-thin, ZFS, Ceph RBD or BTRFS**. On `dir`/NFS storage, set `full_clone: true`, which is much slower.
- A GitHub org, a single repo, or **all repos of your personal account**, plus a GitHub App or a fine-grained token.
- Runner containers must reach the daemon's `runner_listen` port and the internet.

## Setup

### 1. Build the runner template (on a PVE node, as root)

```sh
./template/build-template.sh --vmid 9000 --orchestrator-url http://<daemon-ip>:8081 \
    --storage local-lvm --bridge vmbr1 [--vlan 50] [--github-token-file ~/gh-token]
```

By default this builds **GitHub's own `ubuntu-latest` image (Ubuntu 26.04), trimmed to the tools most jobs need**. It runs GitHub's [actions/runner-images](https://github.com/actions/runner-images) build scripts in the same order and with the same environment as GitHub's Packer template, pinned to a tested commit (`--images-ref` to override), skipping the tool groups you don't select:

| `--groups` | Contents |
|---|---|
| `toolcache` | Python, PyPy, Node and Go in `/opt/hostedtoolcache`, so `setup-*` actions work offline. Only the newest version of each (Python 3.15, PyPy 3.11, Node 26, Go 1.27); `--toolcache-versions all` installs GitHub's full set, and other versions are downloaded by `setup-*` when a job asks for them. `--toolcache-tools` adds `ruby` and `codeql` (or `all`) |
| `cloud` | Azure CLI + DevOps, Az PowerShell, AWS CLI/SAM, Google Cloud CLI, azcopy, Bicep (not installed by default) |
| `dotnet` | .NET SDKs from `--dotnet-versions` (default `10.0`, the LTS release; `all` = GitHub's 8, 9, 10, 11) |
| `docker` | Docker Engine, Compose, Buildx |
| `compilers` | clang, gcc, gfortran (several versions each), CMake, Ninja |
| `android`, `haskell`, `swift`, `java`, `browsers`, `languages`, `services`, `devops` | not installed by default |

The default is `toolcache,dotnet,docker,compilers`, which takes well under an hour and roughly 10 GB (default rootfs 50 GB). Git, `gh`, PowerShell and GitHub's common apt packages are always installed. `--groups all --dotnet-versions all --toolcache-versions all --toolcache-tools all` builds GitHub's complete image, which takes 2–4 hours and ~70 GB (rootfs 100 GB), and runs GitHub's software report and full test suite. Use linked clones (LVM-thin, ZFS, Ceph); a full clone would copy the template for every job.
- The template is made as small as possible at the end of the build. Caches and build leftovers are removed, and freed blocks are discarded with `pct fstrim` (on thin storage, deleted files otherwise keep their space). By default, docs, man pages and Docker's pre-pulled images (Dependabot and agentic-workflow images, about 5 GB, pulled on demand by jobs that use them) are removed too; `--no-slim` keeps them. With linked clones, template size barely affects how fast runners start, but it saves disk space and speeds up full clones, migration and backups.
- `--github-token-file` is optional but recommended. GitHub's scripts make many anonymous GitHub API calls, which are limited to 60 per hour per IP. The token is only sent to `api.github.com` and is removed from the template afterwards. A fine-grained token with no permissions is enough.
- A build that fails part-way (usually a download) can be continued with `--resume`. On storage with snapshots (LVM-thin, ZFS, Ceph) it first rolls back the step that failed, because most of GitHub's scripts cannot run twice.
- Each GitHub install script runs its own tests. For the complete image, GitHub's full test suite also runs at the end. A few of those tests are expected to fail in a container, because kernel parameters and ext4 mount options belong to the host; those failures are reported, not fatal. The software report is then saved as `ubuntu2604-software-report-<vmid>.md`.

Changes needed for LXC (each one fails the build loudly if GitHub changes the line it targets):
- no grub or kernel rootflags
- no snapd
- AppArmor profile loading is allowed to fail
- Homebrew is installed by a temporary unprivileged build user, as on GitHub

Kernel settings are not namespaced, so set GitHub's values on the PVE host, e.g. in `/etc/sysctl.d/90-gh-runners.conf`, then run `sysctl --system`. The build warns about any that differ:

```
fs.inotify.max_user_watches = 655360
fs.inotify.max_user_instances = 1280
vm.max_map_count = 262144
vm.mmap_rnd_bits = 28
fs.aio-max-nr = 1048576
```

`--minimal` builds a small Ubuntu 26.04 template in a few minutes instead. It includes the runner, git, build-essential, Python, `gh`, and Docker (`--no-docker` to skip). It sets the same `ImageOS`/tool cache variables, so `setup-*` actions download what they need.

Both variants match GitHub-hosted runners in the ways workflows notice:
- jobs run as `runner`, uid/gid 1001, with passwordless sudo, in the `docker`, `adm`, `users` and `systemd-journal` groups
- checkouts go to `/home/runner/work/<repo>/<repo>` (profile option `work_folder`)
- the runner service loads `/etc/environment`

Docker is always installed in the full image, and by default in `--minimal`. It comes from Docker's official apt repo with Compose v2 and Buildx, and the container gets `features: nesting=1,keyctl=1`. Clones inherit these features, so the API token never needs to change them, and only `root@pam` can. Docker-in-LXC needs PVE ≥ 9.1, or extra AppArmor tweaks on older versions.

The script also:
- tags the template with `gh-runner` (`--tag`), so clones carry the daemon's tag from the moment they exist
- enables the PVE firewall on the NIC with inbound DROP and MAC filtering (`--no-firewall` to skip). This only takes effect once the datacenter firewall is enabled.
- stops DHCP from sending the hostname, which contains the one-time fetch token
- installs `ghr-bootstrap.service`, cleans up and converts the container to a template

When `ghr-bootstrap.service` starts inside a clone, it:
- reads its hostname
- fetches `/jit/<hostname>` from the daemon
- runs `./run.sh` with the config passed through `ACTIONS_RUNNER_INPUT_JITCONFIG`, not argv
- powers off via `SuccessAction=poweroff`/`FailureAction=poweroff`

**Rebuild the template at least monthly.** GitHub stops sending jobs to runners that are more than 30 days behind the latest release. Outdated runners also self-update on every job, which is slow. Build the new template under a new VMID, point the profile at it and restart the daemon. Delete the old template once none of its linked clones are left.

### 2. Proxmox API token

```sh
./deploy/create-pve-token.sh --pool ghrunners --template 9000 --storage local-lvm
```

This creates the user `ghrunners@pve` and a token. The token gets:
- on the pool `ghrunners`, role `GHRunners`: VM.Allocate, VM.Clone, VM.Audit, VM.PowerMgmt, VM.Config.{CPU,Memory,Network,Options,Disk}, Datastore.AllocateSpace, Datastore.Audit, SDN.Use
- on each template, only `VM.Clone` and `VM.Audit`
- on the storage, and `SDN.Use` on `/sdn/zones`, which is needed even for plain bridges

Set `pool: ghrunners` in every profile. The token cannot touch any guest outside the pool. `--all-vms` grants control over every guest instead; use it only on a single-purpose cluster.

### 3. GitHub credentials

| scope | GitHub App / fine-grained token permission |
|---|---|
| `org:` | Organization → **Self-hosted runners: read & write** |
| `repo:` | Repository → **Administration: read & write** |
| `user:` | Repository → **Administration: read & write**, **Actions: read**; App installed (or token granted) on **All repositories** |
| `poll_repos` / `poll_all_repos` | Repository → **Actions: read** |

#### Personal accounts (`user:`)

GitHub has no account-level runners, so in `user:` mode each one-job runner is registered **on the repository its job came from**. Every runner serves a single job, so in practice this behaves like a pool shared by all your repos. To set it up:
1. Create a GitHub App on your account (Settings → Developer settings → GitHub Apps):
   - permissions: Repository → Administration (read & write) and Actions (read)
   - subscribe to the **Workflow job** event
   - webhook URL `https://<public-host>/webhook`, with a secret
2. Install the App on your account with **All repositories**. Repos you create later are then covered automatically.
3. Configure the daemon:

   ```yaml
   github:
     user: your-login
     app_id: "..."            # or the App's client ID
     installation_id: ...     # from the installation's settings URL
     private_key_file: /etc/pve-gh-runners/github-app.pem
     webhook_secret_file: /etc/pve-gh-runners/webhook-secret
     poll_all_repos: true     # optional safety net for lost webhooks
   ```

A fine-grained token with "All repositories" also works, but personal accounts have no account-wide webhook, so it needs `poll_all_repos: true` or a webhook on every repo.

#### Several accounts

One daemon can serve several accounts, for example your organization and your personal repos. List them under `github.accounts`, each with its own credentials, webhook secret and polling options:

```yaml
github:
  accounts:
    - org: my-org
      app_id: "..."
      installation_id: ...
      private_key_file: /etc/pve-gh-runners/github-app.pem
      webhook_secret_file: /etc/pve-gh-runners/webhook-secret-org
    - user: your-login
      token_file: /etc/pve-gh-runners/github-token-user
      poll_all_repos: true
```

- Each job is handled by the account that owns its repository, and its runner is registered with that account's credentials. Each repository must belong to exactly one account: the same org or user twice, or a `repo:` account inside a configured org or user, is rejected.
- All accounts share the profiles, templates, `max_runners` and ports. Webhooks from every account go to the same `/webhook` URL; an event is only accepted when it is signed with the secret of the account that owns the repository.
- `api_url`, `poll_interval` and a `webhook_secret` / `webhook_secret_file` may also be set next to `accounts:`. Accounts without their own secret use the shared one, which suits a single GitHub App installed on several accounts.
- A profile's `runner_group_id` applies to org runners only. Runner group IDs belong to one org, so with several org accounts set `runner_group_id` on each org account instead.
- Jobs are tracked by repository and ID, and a webhook only affects jobs and runners of the account whose secret signed it. Someone who knows one account's webhook secret cannot interfere with another account's jobs.

Jobs from **public** repositories are ignored unless you set `allow_public_repos: true`, because anyone can open a pull request on a public repo. This applies in every mode, and is set per account.

Webhook: in org or repo settings → Webhooks:
- Payload URL: `https://<public-host>/webhook`
- Content type: `application/json`
- Secret: a long random string
- Events: **Workflow jobs** only

For a GitHub App, subscribe it to the *Workflow job* event instead.

GitHub does **not** retry failed webhook deliveries. If the daemon can be down or unreachable, also list your busiest repos in `poll_repos` as a safety net. Polling alone also works when GitHub cannot reach you at all.

### 4. Install the daemon (in its own small LXC, e.g. Debian, 1 core / 256 MB)

The container needs `features: nesting=1`, because the systemd unit's sandboxing uses mount namespaces. The GUI sets this by default; with the CLI, run `pct set <id> --features nesting=1`. Put it on your LAN, not on the runner bridge. Then, as root inside it:

```sh
# download the latest release (amd64 or arm64)...
curl -fLo pve-gh-runners https://github.com/Philenst/pve-gh-runners/releases/latest/download/pve-gh-runners-linux-$(dpkg --print-architecture)
chmod +x pve-gh-runners
# ...or build it (Go 1.27+): go build -trimpath -ldflags '-s -w' -o pve-gh-runners ./cmd/pve-gh-runners
./deploy/install.sh ./pve-gh-runners
nano /etc/pve-gh-runners/config.yaml               # see config.example.yaml
runuser -u pve-gh-runners -- pve-gh-runners -config /etc/pve-gh-runners/config.yaml -check
systemctl enable --now pve-gh-runners
```

`-check` validates the config and checks that:
- the Proxmox token can see every profile's template
- the PVE version supports `verify_source_ip`
- the GitHub credentials can list runners

### 5. Use it

```yaml
jobs:
  build:
    runs-on: [self-hosted, linux, x64, proxmox]
```

A job goes to the first profile whose `labels` contain **every** label in its `runs-on`. The comparison is case-insensitive. Jobs that match no profile, such as `ubuntu-latest`, are ignored.

`curl http://127.0.0.1:8082/status`, run on the daemon's container, shows the runners and the backlog. Logs: `journalctl -u pve-gh-runners -f`.

## Security notes

- **Self-hosted runners execute arbitrary code from workflows.** Don't use them for public repositories: anyone can open a PR. Jobs from public repos are ignored unless `allow_public_repos: true`. Containers are fresh for every job, but jobs still run on your network.
- Put runner containers on a **dedicated bridge or VLAN**, and firewall it so that it reaches only the internet and the daemon's `runner_listen` port. In particular, block the PVE API (8006), the rest of your LAN, and the webhook port. Enable the datacenter firewall so the template's per-container rules apply.
- Jobs get root inside their container through passwordless sudo, as on GitHub-hosted runners. That includes raw sockets on the runner network. Containers that boot at the same time share that network, so isolation between them depends on the measures above. If you need more, put each runner on a static IP with `ipfilter`, or run untrusted work in VMs.
- The JIT config is a one-time credential:
  - it is handed out once
  - by default it is only handed to the IP Proxmox reports for that container (`verify_source_ip`)
  - it is never logged or shown in `/status`
  - the container hostname includes a 96-bit random token
- The state file (`/var/lib/pve-gh-runners/state.json`, mode 0600) stores JIT configs that have not been claimed yet.
- Expose only `webhook_listen` to the internet. Every request there must carry a valid `X-Hub-Signature-256`.
- The daemon only touches LXC guests that meet all of these conditions:
  - the hostname matches `<name_prefix>-<vmid>-<24 hex>`
  - the guest carries its `tag`, or the daemon created it itself
  - when set, the VMID is in `vmid_min..vmid_max`

  Before stopping or deleting a guest it checks the guest's exact live name again. It only deletes GitHub runner registrations it created itself.
- If you run several daemons on one cluster or org, give each its own `tag`, `name_prefix` and VMID range. To serve several GitHub accounts, one daemon with `github.accounts` is simpler.
- `/status` lists repository names. It listens on `127.0.0.1:8082` only. The runner port serves nothing but `/jit/...` and `/healthz`.

## How scaling works

- One runner container per queued, matching job, up to `max_runners` globally and `max_runners` per profile. Excess jobs wait in a backlog.
- GitHub gives a job to *any* idle runner with matching labels, so the runner created for job A may run job B. If two of our runners simply swapped jobs, nothing happens. Otherwise A goes back to the backlog.
- A job goes back to the backlog whenever its runner disappears without the job having started. Examples: the container never fetched its config, or the runner exited early. Failures to boot count as attempts, and a job is given up after 3.
- When polling, backlog entries that are no longer queued on GitHub are dropped, for example cancelled jobs.
- Clones from one template are serialized, because PVE locks the template during a clone. For large bursts, use several profiles with separate templates.

## Configuration

See [`config.example.yaml`](config.example.yaml). The main timers:

| key | default | meaning |
|---|---|---|
| `boot_timeout` | 5m | container must fetch its config by then, or it is destroyed and the job requeued (3 attempts) |
| `idle_timeout` | 15m | a registered runner that hasn't started a job by then is deregistered and destroyed |
| `max_lifetime` | 6h | hard cap per container |
| `reconcile_interval` | 30s | cleanup pass |
| `backlog_ttl` | 24h | GitHub fails jobs that stay queued for 24h |

## Development

```sh
go test -race ./...
```

The tests run the full lifecycle against fake Proxmox and GitHub APIs, including a stale `/cluster/resources` view:
- provisioning, the one-time JIT fetch and teardown
- capacity limits and the backlog
- boot timeouts and provisioning failures
- idle reaping, adoption after a restart, and the state file
- the orphan sweep
- VMID collisions with foreign guests
- runners that swap jobs or exit without running one, and polling cleanup
- source-IP checks and webhook signatures
