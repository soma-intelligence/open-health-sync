# Benchmark VM runbook

One Azure VM (`vm-wus-07` in `rg-build-07`, `westus`, `Standard_D8as_v6`) runs the `e2e-docker`
jobs as an ephemeral self-hosted GitHub Actions runner. The VM has no public IP and no inbound
rule: you reach it over Tailscale. Runner labels: `self-hosted,linux,x64,bench`; runner name
prefix `linux-x64-07`.

Each start of the `bench-runner` service cleans the previous job's compose projects and work
directory, mints a single-use JIT config, and runs exactly one job. Only trusted events are routed
to it (see `workflows_test.go`).

## Files

| File | What |
|---|---|
| `provision.sh` | creates the resource group, NSG, VM and a budget alert; idempotent |
| `cloud-init.yaml` | first boot: Docker, Tailscale, runner, Go, then `install.sh` |
| `install.sh` | installs the runner scripts, `bench-jitconfig` and the unit; enables it, does not start it |
| `runner/` | the systemd unit and the clean, mint and start scripts |
| `jitconfig/` | `bench-jitconfig`, which mints the JIT config through a GitHub App |

## One-time setup

In this order.

1. Log in to Azure on the maintainer's machine (`az login`) and select the subscription. Make sure
   `~/.ssh/vm07_ed25519.pub` exists (or set `SSH_PUBKEY`).
2. Create a Tailscale auth key: single use, pre-authorized, 1 h expiry. It passes through
   cloud-init (custom data), so it must be worthless after first boot.
3. Create the GitHub App `build-07-bot`. Organization permission: Self-hosted runners, read and
   write. Repository permissions: Contents, Pull requests, Issues, read and write. Install it on
   this repository only. Download its private key.
4. Create the runner group: this repository only, with selected workflows `e2e-docker.yml`.
5. Run the provisioning script:

   ```sh
   TS_AUTHKEY=... BUDGET_EMAIL=... deploy/bench/provision.sh --dry-run   # review
   TS_AUTHKEY=... BUDGET_EMAIL=... deploy/bench/provision.sh
   ```

   `TS_AUTHKEY` and `BUDGET_EMAIL` are required. Pinned defaults exist for `RUNNER_VERSION`,
   `RUNNER_SHA256`, `GO_VERSION` and `GO_SHA256`; override them by environment to bump a version
   (always with the matching sha256). `REPO_REF` (default `main`) is the ref the VM builds
   root-run scripts from: keep it a protected branch or a tag. The script only creates what is
   missing, never deletes or stops anything, and puts a monthly budget of 300 with alerts at 100
   percent actual and forecasted spend.
6. On the VM, over Tailscale, place `/etc/bench/runner.env` and the App private key. Both must be
   `root:root`, mode `600`; the mint script refuses anything else. `runner.env` sets
   `BENCH_GH_APP_KEY` to the key path, plus `BENCH_GH_ORG`, `BENCH_GH_APP_ID`,
   `BENCH_RUNNER_GROUP_ID`, `BENCH_RUNNER_LABELS` (`self-hosted,linux,x64,bench`),
   `BENCH_RUNNER_NAME_PREFIX` (`linux-x64-07`) and `BENCH_RUNNER_WORK`, all read by
   `bench-jitconfig`.
7. Start the service: `sudo systemctl start bench-runner`. It is enabled at boot already.
8. Set the repository variable `BENCH_RUNNER=on`.

## Updating the VM

```sh
sudo git -C /opt/bench-src pull && sudo /opt/bench-src/deploy/bench/install.sh
```

`install.sh` rebuilds `bench-jitconfig`, reinstalls the scripts and the unit, and reloads systemd.

## Kill switch

Set the repository variable `BENCH_RUNNER` to anything but `on`. Every routed job goes back to
`ubuntu-24.04` on its next run. Jobs already queued for the bench runner need a re-run.

## Health

- `systemctl status bench-runner`
- `journalctl -u bench-runner`
- The runner (`linux-x64-07-...`) shows as idle in the runner group.

The JIT handoff file lives in `/run/bench-runner/handoff/jit` and is deleted by the runner as soon
as it reads it.

## Known limits and rules

- The `docker` group is root-equivalent: a job that can run Docker can become root on the VM
  (spec 3.2). That is why only trusted events reach this runner and the VM holds no long-lived
  secret except the App key, which the runner user cannot read.
- The repository setting "Require approval for all outside collaborators" must stay on.
- The VM metadata service is blocked for the runner and bench users and for containers.

## CI

Job `test` in `.github/workflows/ci.yml` has a step "Bench scripts self-test" that runs
`provision_test.sh`, `install_test.sh`, `runner/runner-mint_test.sh` and
`runner/runner-clean_test.sh`. None of them calls Azure or GitHub.
