# Bench infrastructure (rollout step 1) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A dedicated Azure VM, reachable over Tailscale only, that runs this repository's `e2e-docker` jobs as an ephemeral self-hosted GitHub Actions runner for same-repository events, while fork pull requests stay on GitHub-hosted runners.

**Architecture:** `deploy/bench/provision.sh` creates the resource group, NSG, VM and budget with the Azure CLI; `deploy/bench/cloud-init.yaml` prepares the VM (data disk, Docker on `/data`, Tailscale, users `runner` and `bench`, systemd units). Each runner start mints a single-use JIT runner config through a GitHub App (`deploy/bench/jitconfig`, Go standard library), as root, so the `runner` user never reads the App key. Workflows pick the runner with one routing expression, checked by a Go test over `.github/workflows`.

**Tech Stack:** Bash, Azure CLI, cloud-init, systemd, Go 1.26 (standard library plus the existing `gopkg.in/yaml.v3`), GitHub Actions runner (JIT config API).

**Spec:** `docs/superpowers/specs/2026-12-19-continuous-bench-design.md` (sections 3 and 10, step 1).

## Global Constraints

- Names (spec 3.1, de-identified): resource group `rg-build-07`, VM `vm-wus-07`, NSG `nsg-wus-07`, budget `budget-07`, region `westus`, size `Standard_D8as_v6`, Ubuntu 24.04, admin `buildadmin`, SSH key `~/.ssh/vm07_ed25519.pub`, data disk 256 GB Premium SSD at `/data`, runner name prefix `linux-x64-07`, runner labels `self-hosted,linux,x64,bench`, GitHub App `build-07-bot`.
- No product, company or person name in any cloud resource, host, runner, label, tag or in any file this plan adds. `make guard` must pass.
- No public IP. NSG with no inbound allow rule. No auto-shutdown. Budget alert at 300 USD per month.
- No secret in the repository: Tailscale auth key, App key, budget email are read from the environment or placed on the VM by hand.
- Every Go file starts with `// SPDX-License-Identifier: AGPL-3.0-only`; every package has a package comment; shell scripts carry the same SPDX line.
- Standard library first; no new Go module dependency.
- Conventional commits (`ci(bench): ...`, `feat(bench): ...`), no AI attribution, no em dash anywhere. Not user-facing: no `CHANGELOG.md` line.
- Never `git add -A`; add the task's files by name. No git worktree.
- Before Task 1: the branch `feat/tenant-delete` has uncommitted work. Ask the maintainer how to park it; never stash, commit or discard it yourself. Then work on a new branch `ci/bench-infra` from `main`.
- Deviation from spec 3.2, deliberate and stricter: the routing condition allow-lists events (`push`, `schedule`, `workflow_dispatch`, same-repository `pull_request`) instead of `event_name != 'pull_request'`, so `pull_request_target`, `workflow_run` and `issue_comment` never reach the VM. Deviation from spec 3.3: the App also needs the organization permission "Self-hosted runners: Read and write" to mint JIT configs.

## Review Focus

1. **Events other than push and pull_request** (`pull_request_target`, `workflow_run`, `issue_comment`): a reasonable person expects them never to run on the VM. Test `TestRoutingNeverReachesVMForOtherEvents` in Task 1.
2. **VM down or deallocated while routing is on**: jobs would queue for 24 h. Expect one switch (`vars.BENCH_RUNNER`) to send everything back to GitHub-hosted runners, and a timeout on every routed job. Tests `TestRoutedJobsHaveKillSwitch` and `TestRoutedJobsHaveTimeout` in Task 1; runbook line in Task 4.
3. **Secrets leaking**: an API error that prints the installation token, or an App key the `runner` user can read. Tests `TestJITConfigErrorHidesToken` (Task 2) and `TestRunnerUnitMintsAsRoot`, `runner-mint_test.sh` "refuses a key readable by others" (Task 3).
4. **State left by a previous job** (compose project still up, port 18081 held, volumes): the next job fails for no reason of its own. Expect each runner start to clean it. Test `runner-clean_test.sh` in Task 3.
5. **Data disk not mounted at boot** (`nofail`): Docker would fill the 30 GB OS disk. Expect Docker and the runner not to start without `/data`. Test `TestUnitsRequireData` in Task 3.

---

### Task 1: Routing rule for self-hosted jobs

**Files:**
- Create: `deploy/bench/doc.go`
- Create: `deploy/bench/workflows_test.go`
- Modify: `.github/workflows/e2e-docker.yml` (jobs `quickstart` and `console-ui`)
- Add to git: `docs/superpowers/specs/2026-12-19-continuous-bench-design.md`, this plan

**Interfaces:**
- Produces: package `bench` (`deploy/bench`), constant `RunsOnRouted` (the exact `runs-on` string below), test helper `loadWorkflows(t) map[string]workflow` reused by no other task.

The one accepted `runs-on` value for a job that may use the VM (single line in YAML):

```yaml
runs-on: ${{ (vars.BENCH_RUNNER == 'on' && (github.event_name == 'push' || github.event_name == 'schedule' || github.event_name == 'workflow_dispatch' || (github.event_name == 'pull_request' && github.event.pull_request.head.repo.full_name == github.repository))) && fromJSON('["self-hosted","linux","x64","bench"]') || 'ubuntu-24.04' }}
```

- [ ] **Step 1: Write the failing tests** in `deploy/bench/workflows_test.go`, parsing every `.github/workflows/*.yml` with `yaml.v3`:
  - `TestSelfHostedOnlyThroughRouting`: any job whose `runs-on` contains `self-hosted` has `runs-on` exactly equal to `RunsOnRouted`.
  - `TestRoutedJobs`: the set of jobs using `RunsOnRouted` is exactly `{"e2e-docker.yml/quickstart", "e2e-docker.yml/console-ui"}` (a new routed job must be added here on purpose).
  - `TestRoutingNeverReachesVMForOtherEvents`: no workflow that triggers on `pull_request_target`, `workflow_run` or `issue_comment` contains a routed job; and `RunsOnRouted` contains no `!=`.
  - `TestRoutedJobsHaveKillSwitch`: `RunsOnRouted` starts with `${{ (vars.BENCH_RUNNER == 'on' && `.
  - `TestRoutedJobsHaveTimeout`: every routed job sets `timeout-minutes` between 1 and 60.

- [ ] **Step 2: Run to verify they fail**

Run: `go test ./deploy/bench/ -run 'Routing|Routed|SelfHosted' -v`
Expected: FAIL in `TestRoutedJobs` (no routed job yet). The others pass vacuously.

- [ ] **Step 3: Add `doc.go`** (package comment: the bench VM's provisioning files and the checks that keep workflows from sending untrusted code to it) **and set `runs-on: <RunsOnRouted>` on `quickstart` and `console-ui`** in `e2e-docker.yml`. Both already have `timeout-minutes` 25 and 30; keep them.

- [ ] **Step 4: Run to verify they pass**

Run: `go test ./deploy/bench/ -v && go vet ./deploy/bench/`
Expected: PASS. Without the repository variable set, the expression yields `ubuntu-24.04`, so CI behaves as before.

- [ ] **Step 5: Commit**

```bash
git add deploy/bench/doc.go deploy/bench/workflows_test.go .github/workflows/e2e-docker.yml \
  docs/superpowers/specs/2026-12-19-continuous-bench-design.md docs/superpowers/plans/2026-12-19-bench-infra.md
git commit -m "ci(bench): route e2e-docker jobs to a self-hosted runner for trusted events only"
```

### Task 2: JIT runner config minting (`bench-jitconfig`)

**Files:**
- Create: `deploy/bench/jitconfig/main.go`
- Test: `deploy/bench/jitconfig/main_test.go`

**Interfaces:**
- Produces: binary `bench-jitconfig` (installed at `/usr/local/bin/bench-jitconfig` by Task 3). Reads env, prints the `encoded_jit_config` string on stdout and nothing else; exit 1 with a message on stderr on any error.
- Env: `BENCH_GH_API` (default `https://api.github.com`), `BENCH_GH_ORG`, `BENCH_GH_APP_ID`, `BENCH_GH_APP_KEY` (path to the PEM), `BENCH_RUNNER_GROUP_ID`, `BENCH_RUNNER_LABELS` (comma list), `BENCH_RUNNER_NAME_PREFIX`, `BENCH_RUNNER_WORK`.
- Functions (package `main`):
  - `type config struct { API, Org string; AppID, GroupID int64; Key *rsa.PrivateKey; Labels []string; NamePrefix, Work string }`
  - `func loadConfig(getenv func(string) string, readFile func(string) ([]byte, error)) (config, error)`
  - `func appJWT(appID int64, key *rsa.PrivateKey, now time.Time) (string, error)`: RS256, `iat = now-60s`, `exp = now+540s`, `iss = appID` as a string.
  - `func mintJIT(ctx context.Context, hc *http.Client, cfg config, now time.Time) (string, error)`: `GET /orgs/{org}/installation` (Bearer JWT), `POST /app/installations/{id}/access_tokens` (Bearer JWT), `POST /orgs/{org}/actions/runners/generate-jitconfig` (Bearer installation token) with JSON `{"name": "<prefix>-<now.Unix()>", "runner_group_id": <id>, "labels": [...], "work_folder": "<work>"}`; returns `encoded_jit_config` from the 201 answer.

- [ ] **Step 1: Write the failing tests** with `httptest.Server` standing in for the API and a key from `rsa.GenerateKey(rand.Reader, 2048)`:
  - `TestAppJWT`: header `{"alg":"RS256","typ":"JWT"}`; claims `iat == now-60`, `exp == now+540`, `iss == "12345"`; signature verifies with `rsa.VerifyPKCS1v15`.
  - `TestMintJIT`: the three calls arrive in order with the right paths and `Authorization` headers; the generate body has `name == "linux-x64-07-1766102400"` for `now = 2025-12-19T00:00:00Z`, `runner_group_id == 7`, labels `["self-hosted","linux","x64","bench"]`; the function returns `"ENCODED"`.
  - `TestJITConfigErrorHidesToken`: the server answers 403 with body `{"message":"Resource not accessible by integration"}` on generate; the error contains `403` and `generate-jitconfig` and does not contain the installation token string `ghs_test_secret`.
  - `TestLoadConfigMissing`: each required variable missing gives an error naming that variable; a PEM that is not an RSA key (PKCS#1 or PKCS#8) gives an error that names the path, not the content.

- [ ] **Step 2: Run to verify they fail**

Run: `go test ./deploy/bench/jitconfig/ -v`
Expected: FAIL to compile (functions undefined).

- [ ] **Step 3: Implement** `main.go` with `crypto/rsa`, `crypto/sha256`, `encoding/pem`, `crypto/x509`, `net/http`, `encoding/json`. Errors name the endpoint and status only; never include a response body field beyond `message`, never a token. `main` uses a 30 s context timeout and `http.Client{Timeout: 30 * time.Second}`.

- [ ] **Step 4: Run to verify they pass**

Run: `go test ./deploy/bench/jitconfig/ -v && go vet ./deploy/bench/... && make lint`
Expected: PASS, no lint finding.

- [ ] **Step 5: Commit**

```bash
git add deploy/bench/jitconfig/main.go deploy/bench/jitconfig/main_test.go
git commit -m "feat(bench): mint single-use runner configs through a GitHub App"
```

### Task 3: VM image (cloud-init, systemd units, runner start and cleanup)

**Files:**
- Create: `deploy/bench/cloud-init.yaml`
- Create: `deploy/bench/runner/bench-runner.service`
- Create: `deploy/bench/runner/runner-mint.sh` (runs as root, `ExecStartPre=+`)
- Create: `deploy/bench/runner/runner-clean.sh` (runs as root, `ExecStartPre=+`, before mint)
- Create: `deploy/bench/runner/runner-start.sh` (runs as `runner`, `ExecStart`)
- Test: `deploy/bench/cloudinit_test.go`, `deploy/bench/runner/runner-mint_test.sh`, `deploy/bench/runner/runner-clean_test.sh`

**Interfaces:**
- Consumes: `bench-jitconfig` (Task 2), its env file `/etc/bench/runner.env` (root, 0600, written by hand, see Task 4 README).
- Produces: placeholders `@@TS_AUTHKEY@@`, `@@RUNNER_VERSION@@`, `@@RUNNER_SHA256@@` in `cloud-init.yaml`, replaced by `provision.sh` (Task 4). Paths: runner install `/data/runner`, work `/data/runner/work`, JIT handoff file `/run/bench-runner/jit` (owner `runner`, 0600), Docker data root `/data/docker`.

Contents the tests pin:
- `cloud-init.yaml`: packages `docker.io`, `docker-buildx`, `docker-compose-v2`, `git`, `git-lfs`, `jq`, `curl`, `iptables-persistent` (Go and Node are not installed here: jobs use `setup-go` and `setup-node`, and the step 2 plan adds them for `bench-loop`); `fs_setup` on `/dev/disk/azure/data/by-lun/0`, label `data`, mount `LABEL=data /data ext4 defaults,noatime,nofail`; users `runner` (groups `docker`) and `bench` (groups `docker`), both without sudo and without password; `/etc/docker/daemon.json` with `"data-root": "/data/docker"`; drop-in `/etc/systemd/system/docker.service.d/data.conf` with `RequiresMountsFor=/data`; IMDS block: `iptables -A OUTPUT -d 169.254.169.254 -m owner --uid-owner runner -j REJECT` and the same for `bench`, persisted with `iptables-persistent`; Tailscale install and `tailscale up --authkey=@@TS_AUTHKEY@@ --hostname=vm-wus-07`; runner tarball download for `@@RUNNER_VERSION@@` checked with `sha256sum -c` against `@@RUNNER_SHA256@@`, extracted to `/data/runner`, owned by `runner`; `bench-runner.service` installed and enabled.
- `bench-runner.service`: `User=runner`, `RequiresMountsFor=/data`, `After=docker.service network-online.target tailscaled.service`, `ExecStartPre=+/usr/local/lib/bench/runner-clean.sh`, `ExecStartPre=+/usr/local/lib/bench/runner-mint.sh`, `ExecStart=/usr/local/lib/bench/runner-start.sh`, `Restart=always`, `RestartSec=5`.
- `runner-mint.sh`: refuses to run (exit 1, message names the file) when `/etc/bench/runner.env` or the key it points to is not `root:root` mode `600`; loads the env, runs `bench-jitconfig`, writes `/run/bench-runner/jit` as `runner` 0600.
- `runner-start.sh`: reads the JIT file, deletes it, `exec /data/runner/run.sh --jitconfig "$jit"`.
- `runner-clean.sh`: `docker compose ls -q` projects whose name starts with `ohs-e2e` or `bench-` are brought down with `-v`; then `rm -rf /data/runner/work/*`. Leaves other projects alone.

- [ ] **Step 1: Write the failing tests.**
  - Go, `deploy/bench/cloudinit_test.go`: `TestCloudInitData` (fs_setup device, mount line with `nofail`, docker `data-root`), `TestUnitsRequireData` (docker drop-in and `bench-runner.service` both carry `RequiresMountsFor=/data`), `TestRunnerUnitMintsAsRoot` (both `ExecStartPre` lines start with `+`, `User=runner`, clean before mint), `TestCloudInitNoSecret` (contains `@@TS_AUTHKEY@@`; matches no `tskey-`, no `-----BEGIN`, no `ghs_`), `TestUsersNoSudo` (no `sudo` key on `runner` or `bench`), `TestIMDSBlocked` (both iptables lines present).
  - Shell, `runner-mint_test.sh`: with `BENCH_ETC`, `BENCH_RUN` and a fake `bench-jitconfig` on `PATH` (overridable roots for tests), cases "refuses an env file readable by others" (mode 644, exit 1, nothing written), "refuses a key readable by others", "writes the jit file 0600" (output equals the fake's stdout). The `chown` to `runner` is skipped when `BENCH_TEST=1`.
  - Shell, `runner-clean_test.sh`: a fake `docker` on `PATH` that answers `compose ls -q` with `ohs-e2e-ui`, `bench-123`, `other` and logs calls; assert `down -v` for the first two only, and the work dir emptied.

- [ ] **Step 2: Run to verify they fail**

Run: `go test ./deploy/bench/ -v; bash deploy/bench/runner/runner-mint_test.sh; bash deploy/bench/runner/runner-clean_test.sh`
Expected: Go tests FAIL on missing files; shell tests FAIL on missing scripts.

- [ ] **Step 3: Write the five files** with the contents pinned above. Scripts start with `#!/usr/bin/env bash`, the SPDX line and `set -euo pipefail`. Take the current release of `actions/runner` and its linux-x64 SHA-256 from its GitHub releases page at implementation time; they are passed in by `provision.sh`, not written in `cloud-init.yaml`.

- [ ] **Step 4: Run to verify they pass**

Run: `go test ./deploy/bench/... -v && bash deploy/bench/runner/runner-mint_test.sh && bash deploy/bench/runner/runner-clean_test.sh && shellcheck deploy/bench/runner/*.sh`
Expected: PASS, shellcheck clean.

- [ ] **Step 5: Commit**

```bash
git add deploy/bench/cloud-init.yaml deploy/bench/cloudinit_test.go deploy/bench/runner/
git commit -m "feat(bench): VM image with an ephemeral runner that never reads the App key"
```

### Task 4: Provisioning script, CI wiring, runbook

**Files:**
- Create: `deploy/bench/provision.sh`
- Test: `deploy/bench/provision_test.sh`
- Create: `deploy/bench/README.md`
- Modify: `.github/workflows/ci.yml` (job `test`, after "Release tag check self-test")

**Interfaces:**
- Consumes: `cloud-init.yaml` and its placeholders (Task 3).
- Produces: `deploy/bench/provision.sh [--dry-run]`. Required env: `TS_AUTHKEY`, `RUNNER_VERSION`, `RUNNER_SHA256`, `BUDGET_EMAIL`. Optional: `AZ` (default `az`, so tests inject a fake).

Behaviour pinned by the tests:
- Missing required env: exit 2, message names the variable, no `az` call.
- `--dry-run`: prints each mutating `az` command prefixed `would run:`; runs only read calls (`group exists`, `vm show`, `network nsg show`).
- Resource group: `az group create -n rg-build-07 -l westus` only when `az group exists` says `false`.
- NSG: `az network nsg create -g rg-build-07 -n nsg-wus-07` only when missing; never any `nsg rule create`.
- VM: only when `az vm show` fails; `az vm create` with `--size Standard_D8as_v6 --image Ubuntu2404 --admin-username buildadmin --ssh-key-values ~/.ssh/vm07_ed25519.pub --public-ip-address "" --nsg nsg-wus-07 --data-disk-sizes-gb 256 --storage-sku Premium_LRS --custom-data <temp file>`; no `--nsg-rule`.
- Custom data: placeholders replaced into a `mktemp` file that is deleted on exit (trap), never printed, even in `--dry-run` (it prints `--custom-data <redacted>`).
- Budget: `az rest --method put` on `.../resourceGroups/rg-build-07/providers/Microsoft.Consumption/budgets/budget-07?api-version=2023-05-01`, body amount `300`, `timeGrain` `Monthly`, notifications at 100 percent actual and 100 percent forecasted to `BUDGET_EMAIL`. Run every time (PUT is idempotent).
- Never calls `az vm delete`, `az group delete`, `az vm deallocate` or `az vm auto-shutdown`.

- [ ] **Step 1: Write the failing tests** in `provision_test.sh` with a fake `az` that logs its arguments and answers `group exists`, `vm show`, `network nsg show` from env (`FAKE_GROUP`, `FAKE_VM`, `FAKE_NSG` = `yes|no`). Cases: "missing TS_AUTHKEY", "dry run creates nothing", "fresh subscription creates group, nsg, vm, budget", "second run only puts the budget", "vm create has no public ip and no nsg rule", "secret never on stdout or stderr" (with `TS_AUTHKEY=tskey-test-secret`, both outputs and the fake log, except the custom-data file content, do not contain it), "temp file removed".

- [ ] **Step 2: Run to verify it fails**

Run: `bash deploy/bench/provision_test.sh`
Expected: FAIL, `provision.sh` missing.

- [ ] **Step 3: Write `provision.sh`** to the behaviour above, then `README.md` (runbook):
  - One-time setup, in order: Azure login on the maintainer's machine; create a Tailscale auth key (single use, pre-authorized, 1 h expiry); create the GitHub App `build-07-bot` (organization permission Self-hosted runners read and write; repository permissions Contents, Pull requests, Issues read and write; install on this repository only); create the runner group (this repository only, selected workflows `e2e-docker.yml`); `RUNNER_VERSION=... RUNNER_SHA256=... TS_AUTHKEY=... BUDGET_EMAIL=... deploy/bench/provision.sh`; on the VM over Tailscale, place `/etc/bench/runner.env` and the App key, both `root:root 600`; `systemctl start bench-runner`; set repository variable `BENCH_RUNNER=on`.
  - Kill switch: set `BENCH_RUNNER` to anything but `on` and every routed job goes back to `ubuntu-24.04` on its next run.
  - Health: `systemctl status bench-runner`, `journalctl -u bench-runner`, the runner listed idle in the runner group.
  - Known limit: `docker` group is root-equivalent (spec 3.2).
  - Repository setting "Require approval for all outside collaborators" must stay on.
  - CI wiring in `ci.yml`, job `test`, new step "Bench scripts self-test": `bash deploy/bench/provision_test.sh && bash deploy/bench/runner/runner-mint_test.sh && bash deploy/bench/runner/runner-clean_test.sh`.

- [ ] **Step 4: Run to verify it passes**

Run: `bash deploy/bench/provision_test.sh && shellcheck deploy/bench/*.sh && go test ./deploy/bench/... && scripts/check-pinned-actions.sh`
Expected: PASS everywhere.

- [ ] **Step 5: Commit**

```bash
git add deploy/bench/provision.sh deploy/bench/provision_test.sh deploy/bench/README.md .github/workflows/ci.yml
git commit -m "feat(bench): idempotent VM provisioning with no public ip and a budget alert"
```

### Task 5: Bring-up and proof (with the maintainer)

Steps marked **(maintainer)** need credentials the agent does not have (Azure login, GitHub App creation, Tailscale key). The agent prepares commands and checks results.

**Files:** none new. Evidence goes in the pull request description.

- [ ] **Step 1 (maintainer):** one-time setup from the README, up to `provision.sh` (first with `--dry-run`, read the plan, then for real).
- [ ] **Step 2:** on the VM over Tailscale, check: `findmnt /data` is the 256 GB disk; `docker info -f '{{.DockerRootDir}}'` prints `/data/docker`; `sudo -u runner curl -s -m 3 http://169.254.169.254/metadata/instance?api-version=2021-02-01 -H Metadata:true` fails; `ss -tlnp` shows no listener on the Azure NIC other than what Tailscale needs.
- [ ] **Step 3 (maintainer):** place `runner.env` and the key, `systemctl start bench-runner`, set `BENCH_RUNNER=on`.
- [ ] **Step 4:** open the pull request for this branch. Expected: `e2e-docker` jobs run on a runner named `linux-x64-07-<unix>` and pass; the runner disappears from the group after each job and a new one appears.
- [ ] **Step 5:** reboot the VM. Expected: `bench-runner` comes back by itself and takes the next job. Then set `BENCH_RUNNER=off` and re-run the jobs. Expected: they run on `ubuntu-24.04`. Set it back to `on`.
- [ ] **Step 6:** add the evidence (job links, runner names, the checks of step 2) to the pull request description. No AI attribution in it.
