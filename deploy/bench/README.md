# Benchmark VM runbook

One Azure VM (`vm-wus-07` in `rg-build-07`, `westus`, `Standard_D8as_v6`) runs the `e2e-docker`
jobs as an ephemeral self-hosted GitHub Actions runner. The VM has no public IP and no inbound
rule. Tailscale is optional; without it you administer it through `az vm run-command` (see
"Access"). It reaches the internet through a NAT gateway (outbound only).
Runner labels: `self-hosted,linux,x64,bench`; runner name prefix `linux-x64-07`.

Each start of the `bench-runner` service cleans the previous job's compose projects, orphan
volumes, buildx builders and work directory, mints a single-use JIT config, and runs exactly one
job.

## Access

The VM has no public IP and no inbound rule. Tailscale is optional: when `provision.sh` gets a
`TS_AUTHKEY` the VM joins your tailnet at first boot. Without it, run commands on the VM through
the Azure control plane:

```sh
az vm run-command invoke -g rg-build-07 -n vm-wus-07 --command-id RunShellScript --scripts 'systemctl status bench-runner --no-pager'
az vm run-command invoke -g rg-build-07 -n vm-wus-07 --command-id RunShellScript --scripts 'journalctl -u bench-runner -n 50 --no-pager'
az vm run-command invoke -g rg-build-07 -n vm-wus-07 --command-id RunShellScript --scripts 'cloud-init status --long'
```

## Who can run a job here

The `runs-on` expression in `e2e-docker.yml` only routes: it sends trusted events to the bench
labels and everything else to `ubuntu-24.04` (see `workflows_test.go`). It does not enforce
anything, because a pull request runs the workflow file of its own merge commit: a fork can edit
`runs-on` to ask for `[self-hosted, bench]`.

Trust is enforced by two things:

- On the VM, the runner's job-started hook (`runner/job-started.sh`, installed root-owned as
  `/usr/local/lib/bench/job-started.sh` and set by `runner-start.sh` through
  `ACTIONS_RUNNER_HOOK_JOB_STARTED`). It fails the job at "Set up job", before any step runs,
  unless the repository is `BENCH_REPO` (from `/etc/bench/hook.env`, written by cloud-init), the
  workflow file is `e2e-docker.yml` of that repository, the event is `push`, `schedule`,
  `workflow_dispatch` or a `pull_request` whose head branch is in that repository, and the actor
  is not `dependabot[bot]`. Each refusal logs one line `bench: refused: <reason>`.
- The repository setting "Require approval for all outside collaborators", which must stay on.

## Files

| File | What |
|---|---|
| `provision.sh` | creates the resource group, NSG, NAT gateway and its IP, VNet and subnet, VM and a budget alert; idempotent |
| `vm-secrets.sh` | places `runner.env` and the App key on the VM through `az vm run-command`; never prints them |
| `cloud-init.yaml` | first boot: Tailscale (optional), Docker, runner, Go, `hook.env`, then `install.sh` |
| `install.sh` | installs the runner scripts, the job-started hook, `bench-jitconfig` and the unit; enables it, does not start it |
| `runner/` | the systemd unit, the clean, mint and start scripts and the job-started hook |
| `jitconfig/` | `bench-jitconfig`, which mints the JIT config through a GitHub App |

## One-time setup

In this order.

1. Log in to Azure on the maintainer's machine (`az login`) and select the subscription
   (`az account set`); `provision.sh` stops if no subscription is selected. Make sure
   `~/.ssh/vm07_ed25519.pub` exists (or set `SSH_PUBKEY`).
2. Optional: create a Tailscale auth key (single use, pre-authorized, 1 h expiry). It passes
   through cloud-init (custom data), so it must be worthless after first boot. Skip it to run
   without Tailscale.
3. Create the GitHub App `build-07-bot`. Organization permission "Self-hosted runners: Read and
   write", and nothing else. Install it on this repository only. Download its private key. The
   Contents, Pull requests and Issues permissions the autofix needs come with rollout step 4
   (spec section 10), under a separate identity held by the `bench` user, never by this App.
4. Check the organization plan, then create the runner group. The group must tick "Allow public
   repositories" (this repository is public). Custom runner groups and "selected workflows" need
   a paid organization plan: on a paid plan, limit the group to this repository and to the
   workflow `e2e-docker.yml`. On the Free plan the runner goes to the default group (id `1`, which
   is the `BENCH_RUNNER_GROUP_ID` default); its "Allow public repositories" must be on. The
   job-started hook is then the only workflow restriction.
5. Check the VM size and the quota in `westus`, then run the provisioning script:

   ```sh
   az vm list-skus -l westus --size Standard_D8as_v6 -o table   # empty Restrictions column
   az vm list-usage -l westus -o table | grep -i 'DASv6'         # 8 vCPUs free at least
   deploy/bench/provision.sh --dry-run   # review
   deploy/bench/provision.sh
   ```

   No env is required. `TS_AUTHKEY` (optional) joins the VM to Tailscale. Budget alerts go to the
   subscription Owner role; `BUDGET_EMAIL` (optional) adds an address. Pinned defaults exist for `RUNNER_VERSION`,
   `RUNNER_SHA256`, `GO_VERSION` and `GO_SHA256`; override them by environment to bump a version
   (always with the matching sha256). `REPO_REF` (default `main`) is the ref the VM builds
   root-run scripts from: keep it a protected branch or a tag. `REPO_URL` (default: the `origin`
   remote, normalised to `https://github.com/<owner>/<repo>`) is the repository the VM clones;
   its `<owner>/<repo>` becomes `BENCH_REPO`, the only repository the job-started hook accepts.

   The script looks up each resource and creates only what is missing, the budget included (so
   the budget keeps its start date); it never updates, deletes or stops anything. The VM gets
   an NVMe disk controller (`Standard_D8as_v6` has no SCSI). Outbound traffic leaves through the
   NAT gateway `nat-07` and its static IP `pip-nat-07`; the gateway costs about 35 USD a month,
   inside the monthly budget of 300 USD (alerts at 100 percent actual and forecasted spend).
6. Check that the data disk is there and mounted, through run-command (or Tailscale):
   `ls -l /dev/disk/azure/data/by-lun/` lists `0`, and `findmnt /data` shows it. Then place
   `/etc/bench/runner.env` and the App private key with `vm-secrets.sh`, from the maintainer's
   machine (no inbound network needed):

   ```sh
   APP_KEY_FILE=~/Downloads/build-07-bot.private-key.pem BENCH_GH_APP_ID=<app id> BENCH_GH_ORG=<org> \
     deploy/bench/vm-secrets.sh --dry-run
   APP_KEY_FILE=... BENCH_GH_APP_ID=... BENCH_GH_ORG=... deploy/bench/vm-secrets.sh --start
   ```

   It writes both files `root:root`, mode `600` (the mint script refuses anything else), and with
   `--start` restarts the service. Optional env: `BENCH_RUNNER_GROUP_ID` (default `1`),
   `BENCH_RUNNER_LABELS` (`self-hosted,linux,x64,bench`), `BENCH_RUNNER_NAME_PREFIX`
   (`linux-x64-07`), `BENCH_RUNNER_WORK` (`/data/runner/work`, emptied by `runner-clean.sh`
   before each job). The key and the payload are never printed; the script deletes its own copy
   on the VM. It exits 1 and shows the remote output unless the VM confirms. Confirm anyway:
   `az vm run-command invoke -g rg-build-07 -n vm-wus-07 --command-id RunShellScript --scripts 'ls -l /etc/bench'`
   (`runner.env` and `app.pem`, both `-rw------- root root`).
7. Start the service if you did not pass `--start`: `systemctl start bench-runner` (through
   run-command, or `sudo` over Tailscale). It is enabled at boot already.
8. Set the repository variable `BENCH_RUNNER=on`.

## Updating the VM

```sh
sudo git -C /opt/bench-src pull && sudo /opt/bench-src/deploy/bench/install.sh
```

`install.sh` rebuilds `bench-jitconfig`, reinstalls the scripts, the hook and the unit, and
reloads systemd.

## Kill switch and a VM that is down

Set the repository variable `BENCH_RUNNER` to anything but `on`. Every routed job goes back to
`ubuntu-24.04` on its next run.

`timeout-minutes` bounds how long a job runs, not how long it waits in the queue. If the VM is
down while `BENCH_RUNNER=on`, routed jobs stay queued. Then: set `BENCH_RUNNER` to `off`, cancel
the queued runs, and re-run them; they go to `ubuntu-24.04`. Nothing alerts on an offline runner
yet: the heartbeat comes with rollout step 2.

## Health

- `systemctl status bench-runner`
- `journalctl -u bench-runner`
- A job the hook refused fails at "Set up job" with a `bench: refused: <reason>` line in its log.
- The runner (`linux-x64-07-...`) shows as idle in the runner group.

The JIT handoff file lives in `/run/bench-runner/handoff/jit` and is deleted by the runner as soon
as it reads it. When the runner keeps failing (GitHub down, App key revoked), systemd backs off
between restarts up to one try every 10 minutes.

## Known limits and rules

- The `docker` group is root-equivalent: a job that can run Docker can become root on the VM
  (spec 3.2). That is why only trusted events may run here (job-started hook) and the VM holds no
  long-lived secret except the App key, which the runner user cannot read.
- The repository setting "Require approval for all outside collaborators" must stay on.
- The VM metadata service (169.254.169.254) is blocked for processes of the `runner` and `bench`
  users and for containers on Docker bridge networks. Containers on the host network (for example
  Playwright in `console_ui.sh`) are not covered: their traffic leaves under the container's own
  uid, not `runner` or `bench`. No managed identity is attached to the VM, so the metadata service
  hands out no Azure token.
- Docker images live under `/data/docker` (overlay2) because the containerd snapshotter is off.
  Check with `docker info --format '{{.Driver}} {{.DockerRootDir}}'`, which prints
  `overlay2 /data/docker`.

## CI

Job `test` in `.github/workflows/ci.yml` has a step "Bench scripts self-test" that runs
`provision_test.sh`, `install_test.sh`, `vm-secrets_test.sh`, `runner/runner-mint_test.sh`,
`runner/runner-clean_test.sh` and `runner/job-started_test.sh`. None of them calls Azure or
GitHub.
