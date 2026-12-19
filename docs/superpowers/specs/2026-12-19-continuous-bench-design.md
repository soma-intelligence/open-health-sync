# Continuous end-to-end bench on a dedicated VM

Status: design approved 2026-12-19, not implemented.

## 1. Goal

Run every test of this repository, and a continuous end-to-end user bench, on one dedicated
Linux VM instead of the maintainer's laptop. The bench drives Open Health Sync the way people
use it (operator, integrator, agent over MCP, docs reader), checks what they see against the
API and the database, scores every console screen against a written UI grid, and opens fix pull
requests for what it finds. The aim is a product that works end to end, proven every night.

Success, measured:

- Every same-repository pull request and every push to `main` runs the `quick` lane on the VM in
  12 minutes or less.
- Every night runs the full catalogue, the audit probes, persona sessions and the autofix pass,
  and pushes a report.
- No local resources: nothing in this design runs on the maintainer's machine.
- Trends (pass rate, flaky rate, grid scores, dead clicks, usability score, latencies) are kept
  night after night, so a UX regression shows even when every scenario passes.

Out of scope: iOS simulators and the Swift SDK sample apps (they need macOS), the Bluetooth
bridge hardware path, real vendor accounts. The `sandbox` connector stands in for vendors.

## 2. Decisions

| # | Decision | Choice |
|---|---|---|
| D1 | Design system work | Score first, then migrate screen by screen, guided by the scores. |
| D2 | Machine | A dedicated VM that is also a self-hosted GitHub Actions runner. |
| D3 | Names | De-identified. No product or company name in any cloud resource, host, runner or tag. |
| D4 | Persona engine | A headless agent CLI on the VM (`AGENT_CMD`), mid-size model, daily dollar cap. |
| D5 | On findings | Report and open fix pull requests from the start. Never merge. |
| D6 | Reports | A separate private repository, one folder per run. |
| D7 | Uptime | On 24/7. |
| D8 | Bench code | A Node orchestrator in this repository (`test/bench/`), Playwright as web driver. |
| D9 | Accent colour | Keep the OHS green as the one accent. Adopt the structure rules, not another hue. |

## 3. Infrastructure

### 3.1 Resources

| Resource | Value |
|---|---|
| Resource group | `rg-build-07`, region `westus` |
| VM | `vm-wus-07`, `Standard_D8as_v6` (8 vCPU, 32 GB), Ubuntu 24.04 |
| Data disk | 256 GB Premium SSD at `/data`: Docker data root, Go, npm and Playwright caches, bench runs |
| Network | No public IP. NSG with no inbound allow rule. Access over Tailscale only. |
| SSH | Admin user `buildadmin`, key `~/.ssh/vm07_ed25519` on the maintainer's machine |
| Shutdown | None (24/7) |
| Budget | Azure budget on the resource group, alert at 300 USD per month |

Provisioning lives in `deploy/bench/`:

- `provision.sh`: `az group create`, VM, data disk, NSG, budget. Idempotent, prints what it
  would change with `--dry-run`.
- `cloud-init.yaml`: packages (Docker, Go 1.26, Node 22, jq, git, git-lfs), data disk mount,
  Tailscale, the two Linux users, the systemd units.
- `README.md`: one-time manual steps (Tailscale join, agent CLI login, GitHub App key, runner
  registration token) and daily operations.

No secret is ever committed. Secrets are placed once on the VM by the maintainer.

### 3.2 Runner and security

This repository is public. A self-hosted runner that accepts pull requests from forks would run
untrusted code on the VM, next to the agent session and the GitHub App key. The design closes
that path:

- Pull requests from forks stay on GitHub-hosted `ubuntu-latest` runners and never reach the VM.
- Every self-hosted job carries
  `if: github.event_name != 'pull_request' || github.event.pull_request.head.repo.full_name == github.repository`.
- That expression in the workflow file only routes: a pull request runs the workflow file of its
  own merge commit, so a fork can rewrite it. Trust is enforced on the VM by a job-started hook
  (`deploy/bench/runner/job-started.sh`, root-owned, set through
  `ACTIONS_RUNNER_HOOK_JOB_STARTED`): it fails the job at "Set up job" unless the repository is
  this one, the workflow file is `e2e-docker.yml`, the event is `push`, `schedule`,
  `workflow_dispatch` or a same-repository `pull_request`, and the actor is not
  `dependabot[bot]`. The hook and the approval setting below are what enforce trust.
- The runner sits in a runner group limited to this repository and to the bench workflows.
- The runner is ephemeral (`--ephemeral`): it registers again after each job, with no state left.
- Repository setting "Require approval for all outside collaborators" stays on. The maintainer
  sets it; the bench never changes repository settings.

Two Linux users:

| User | Runs | Holds secrets |
|---|---|---|
| `runner` | GitHub Actions jobs (`quick` on pull requests and pushes) | Runner registration only |
| `bench` | systemd service `bench-loop` (`nightly`, `explore`, `hunt`, autofix) | Agent CLI session, GitHub App key, deploy key of the reports repository |

Known limit: membership of the `docker` group is root-equivalent, so a `runner` job could read
`bench` files. The user split guards against mistakes, not against hostile code. The no-fork
rule above is what guards against hostile code.

### 3.3 GitHub identity for fix pull requests

Two identities, never merged into one:

- Rollout step 1: a private, de-identified GitHub App, `build-07-bot`, installed on this
  repository only. It holds a single permission, the organization permission "Self-hosted
  runners: Read and write", used by the root-only mint script to register the ephemeral runner.
- Rollout step 4 (autofix): contents write, pull requests write and issues write arrive under a
  separate identity, held by the `bench` user and installed on this repository and on the
  reports repository only. The runner user never holds it.

No merge right; branch protection on `main` is unchanged. Branches are named `bench/fix-<id>`.
Commits follow the repository rules: conventional messages, no AI attribution of any kind (the
`no-ai-attribution` job must pass).

## 4. The bench (`test/bench/`)

### 4.1 Layout

| Path | Content |
|---|---|
| `test/bench/run.mjs` | Orchestrator: lanes, scenarios, verdicts, run log, report. No npm dependency of its own. |
| `test/bench/lib/` | `stack.mjs` (compose up/down), `web.mjs` (Playwright), `api.mjs`, `cli.mjs`, `mcp.mjs`, `db.mjs` (read-only SQL), `yaml.mjs`, `verdict.mjs`, `cost.mjs`, `report.mjs`, `scan.mjs` |
| `test/bench/lib/*.test.mjs` | Unit tests of the bench itself (`node --test`) |
| `test/bench/scenarios/*.yaml` | Declarative scenarios (section 4.5) |
| `test/bench/personas/*.md` | Persona sheets (section 4.7) |
| `test/bench/fixtures/seed.mjs` | Fixed seed (section 4.3) |
| `test/bench/grid/` | `ui-grid.md`, `tokens-lint.mjs`, `contrast.mjs`, `shotcheck.mjs`, `shotdiff.mjs`, baselines |
| `test/bench/autofix/` | Candidate selection and the agent brief template |
| `test/bench/loop.sh` | Entry point of `bench-loop` (section 6) |

Playwright comes from the version already pinned in `web/console/package.json` and runs in the
`mcr.microsoft.com/playwright` image, as `test/e2e/console_ui.sh` does today.

### 4.2 Stack under test

Each run starts from nothing:

- Image built from the commit under test, `deploy/docker-compose.yml`, compose project
  `bench-<run>`, host ports 18100 and up, `OHS_SANDBOX_ENABLED=true`, `OHS_CONSOLE=true`.
- At the end: `docker compose down -v`. Nothing is left.

### 4.3 Seed

`seed.mjs` always creates the same things in the same order, so screenshots compare from one
night to the next:

- Two tenants. `bench-admin` is created first and is the instance admin. `bench-other` checks
  tenant isolation.
- Four users in `bench-admin`: one empty; one filled by `ohs seed --demo`; one with the Apple
  Health fixture `connectors/applehealth/testdata/e2e` uploaded through the API and processed by
  the ETL; one connected to the `sandbox` connector through the real OAuth flow (consent page,
  token, backfill, refresh).
- One webhook endpoint pointing at a local receiver, two API keys (one read-only).

All values are invented. Clocks and relative dates are the only variable parts; screenshot
comparisons mask them.

### 4.4 Drivers and oracle

| Driver | Reaches |
|---|---|
| `web` | Playwright: console, setup page, sandbox consent page |
| `api` | Raw HTTP: REST, FHIR R4, Open mHealth, CSV, Parquet |
| `cli` | `ohs` inside the container: `doctor`, `admin`, `import`, `migrate`, `seed` |
| `mcp` | MCP client against `ohs mcp` |

Ground truth is the API plus read-only SQL on Postgres. Every query filters on `tenant_id` and
`user_id`. A value shown in the console must equal the value from the API and from the
database, with the same unit. A screen that shows something else is a bug, even if it looks
right.

### 4.5 Scenario format

```yaml
id: D1
title: One reading, same value everywhere
persona: P2
lane: [quick, nightly]
fixtures: [demo-user]
steps:
  - web:  { goto: "/users/{demo-user}/data", wait: "[data-testid=reading-row]" }
  - web:  { read: "[data-testid=reading-row]:first-child", as: shown }
  - api:  { get: "/v1/users/{demo-user}/quantities?limit=1", as: rest }
  - api:  { get: "/fhir/Observation?subject={demo-user}&_count=1", as: fhir }
  - wait: { db: "select count(*) from ohs_data.quantity where tenant_id=$t and user_id=$u", gt: 0, timeout_ms: 5000 }
checks:
  - equal: [shown.value, rest.value, fhir.valueQuantity.value]
  - equal: [shown.unit, rest.unit, fhir.valueQuantity.unit]
  - screenshot: [light, dark]
```

`sla_ms` on a step measures the time from the action to the visible result. Paths and field
names in the example are illustrative; the scenarios use the routes of `api/openapi.yaml`.

Selectors: the console gets stable `data-testid` attributes named `<screen>.<element>`
(`users.row`, `keys.create`, `settings.apply`), listed in `test/bench/CONTRACT.md`. Adding an
id never changes layout or visible text.

### 4.6 Catalogue (first version, about 35 scenarios)

| Family | Covers |
|---|---|
| A. Install | Quickstart, setup page, first admin, `ohs doctor` green, upgrade from the previous release |
| B. Console admin | Users, keys, jobs, audit, settings Review and Apply, tenant switch, read-only session |
| C. Connect and sync | Sandbox OAuth end to end, backfill, token refresh, Apple Health upload, user deletion, tenant deletion |
| D. Data | One reading equal in console, REST, FHIR, Open mHealth and CSV, value and unit |
| E. Webhooks | Delivery, retry, signature, disable |
| F. MCP | An agent lists users, reads trends, exports |
| G. Resilience | Restart during a job, Postgres down and back, backup and restore (wraps `make reliability`, `make backup-test`, `make upgrade-test`) |
| H. Performance | First page time, API p95, backfill duration |

The probes of `test/e2e/console-ui/audit.spec.ts` (axe, keyboard, empty, loading, error,
offline, session, forms, phone width, large text) run as `nightly` scenarios.

### 4.7 Personas

| Id | Persona | Tools in an explore session | Watches |
|---|---|---|---|
| P1 | Self-hoster, first hour | Terminal, browser | Quickstart to first data without help; empty states that explain nothing they do not need |
| P2 | Integrator | Terminal, HTTP, browser | API key, SDK call, webhook, export; errors that say what to do |
| P3 | Operator | Browser, terminal | Tenants, jobs, audit, backup; status readable without opening a row |
| P4 | Chaotic | Browser | Double submit, back in bursts, huge input, reload mid-form; no 5xx, no raw JSON, no stuck spinner |
| P5 | AI agent over MCP | MCP client | Tools discoverable, answers in units, no health value in an error |
| P6 | Accessibility | Browser (keyboard only, large text, forced colours, reduced motion) | Every control labelled, logical order, nothing clipped |
| P7 | Docs reader | Terminal, browser, the docs pages | Follows one `docs/how-to/*.md` page literally. A command from the docs that fails is a FAIL. |

### 4.8 Lanes

| Lane | When | Content | Target |
|---|---|---|---|
| `quick` | Each same-repository pull request, each push to `main` (CI job on the VM) | A1, B1 to B3, C1, D1, E1, F1 | 12 min or less |
| `nightly` | 01:00 PT | Whole catalogue, audit probes, reference screenshots, grid scoring | 60 min or less |
| `explore` | After `nightly`, then continuously within the dollar cap | Persona sessions, 60 actions and 20 minutes each | Dollar cap |
| `hunt` | Idle time | `--repeat 20` on scenarios marked FLAKY | Until the next job |

### 4.9 Verdicts

- PASS, FAIL, FLAKY, BLOCKED. A failing scenario runs once more; a pass on the second try is
  FLAKY. Three FLAKY in seven nights puts the scenario in quarantine (it still runs, it no
  longer blocks) and opens an issue.
- BLOCKED only for a cause outside the product (registry down, disk full), with the cause.
- Blocking FAIL in every lane: a 5xx, a JavaScript error, a console value that differs from the
  API, a health value in a log line.

### 4.10 Persona sessions

The agent receives the persona sheet, a goal, a budget (60 actions, 20 minutes) and only the
tools of that persona (section 4.7). It gets neither the source code nor the database. At each
step it writes one line to `explore-<persona>.jsonl`:

```json
{"t":12.4,"surface":"web","intent":"create a read-only key","action":"click keys.create","observed":"the dialog has no read-only choice","feeling":"doubt","severity":"medium"}
```

The orchestrator checks invariants at each step: no 5xx, no page error, no raw JSON on screen, no
spinner over 30 s, console equal to API. Measures per session: task success (yes, partial, no),
time and action count against the shortest known path, back-tracks, dead clicks (no change in
UI or API within 1 s), hesitations, errors seen, a five-question usability score with one
sentence each. Each action is stored as a scenario step, so `run.mjs --replay <file>` plays the
session again on a new build, and an irritant found one night becomes a regression scenario.

`AGENT_CMD` and the model name live in `/etc/bench/agent.env` on the VM, not in this repository.

## 5. Design system: score, then migrate

### 5.1 Current state

`web/console/src/styles/ohs-tokens.css` is already the single token source (OHS green as the
action colour), copied into `docs-site/app/` and the portal. TSX files hold no colour literal.
The debt is in CSS: 34 distinct hex values and 281 `px` values across the stylesheets.

### 5.2 Rules adopted (D9)

- One accent, the OHS green, for the primary action and the active state only.
- One amber for "needs attention", nothing else in amber. Non-blocking warnings use secondary
  text and an icon, no colour.
- Dark surfaces in layers by lightness (page, raised, nested), flat: no gradient, glow or
  decorative shadow.
- Spacing on a 4 px grid: 2, 4, 6, 8, 12, 16, 20, 24, 32, 48. Off-grid values snap per file with
  screenshot review.
- One type scale; numbers in bold; text grows with browser zoom and large text without clipping.
- Only necessary text: titles, labels, buttons, values. No subtitle that explains the UI.

### 5.3 Phase 1: scoring (from the first night)

`test/bench/grid/ui-grid.md` scores each screen 0, 1 or 2 per criterion, in light and dark, at
normal and large text, into `ui-score.json`, with a one-line reason per criterion. Scoring runs
through `AGENT_CMD` on the reference screenshots.

| # | Criterion |
|---|---|
| U1 | Reading column with a bounded width; nothing stretches across a wide window |
| U2 | One primary action per screen, always in the same place |
| U3 | Details folded by default (job logs, raw payloads), one click to open |
| U4 | Data tables readable: units, aligned numbers, monospace only for ids and code |
| U5 | Destructive actions in a dialog with two clear buttons |
| U6 | Status readable without opening a row (connection, job, webhook) |
| U7 | Keyboard first: visible focus, logical tab order, shortcuts where useful |
| U8 | Minimal chrome: count of visible controls per screen |
| U9 | Phone width: read and decide in three screens or fewer |
| S1 | One accent colour, only for the primary action and the active state |
| S2 | Flat layered surfaces, no gradient, glow or decorative shadow |
| S3 | Bold titles, bold numbers, nothing clipped at large text |
| S4 | Sober motion, reduced motion respected |
| S5 | Only necessary text |
| S6 | Human, short messages; never raw JSON or a bare error code |
| S7 | Monochrome icons, one weight |

Mechanical gates, no model involved, that block a pull request:

- `tokens-lint`: the count of hex literals and off-scale `px` values per file never rises. A
  committed baseline only goes down.
- `contrast`: every text and background pair of the tokens meets WCAG 2.2 AA. Known debt is a
  list that only shrinks.
- `shotcheck`: rejects blank, uniform or wrong-screen captures, and light captures whose mean
  luminance is under 0.5.
- `shotdiff`: pixel diff before and after, clocks and dates masked; writes a montage
  (before, after, diff) per pair.

### 5.4 Phase 2: migration

- Order: the screen with the lowest grid score and the most persona irritants goes first.
- One fix pull request per screen (section 7), with before, after and diff montages, the score
  delta and the lint counts going down.
- A score drop on a screen the pull request does not touch blocks it.
- `ohs-tokens.css` stays the single source. A change reaches the docs-site and portal copies by
  script, never by hand, and the bench also screenshots the docs site.

## 6. The loop on the VM

`bench-loop` (systemd, `Restart=always`, user `bench`) runs `test/bench/loop.sh`:

1. 01:00 PT: pull `main`, `nightly`, then grid scoring, then `explore` for each persona in turn,
   then autofix.
2. The rest of the day: `explore` sessions in rotation, then `hunt`, within the daily dollar cap.
3. When a `quick` CI job starts, `explore` and `hunt` pause (lock files in `/data/bench/locks/`)
   and resume after it.

Guards:

- Daily agent cap, default 25 USD, tracked per session in `cost.jsonl`. Over the cap,
  `explore`, `hunt`, scoring and autofix stop; `quick` and `nightly` scenarios still run.
- Disk: daily `docker system prune` of bench images and removal of local runs older than 7 days
  (they stay in the reports repository).
- Heartbeat: each loop iteration writes `heartbeat.json` to the reports repository. A scheduled
  workflow there opens an issue when it is older than 3 hours.

## 7. Autofix

After `nightly` and `explore`:

1. Candidates: FAIL reproduced twice out of two, persona irritants rated `high`, the lowest
   scored screen (section 5.4). At most 3 pull requests per night.
2. Each candidate gets a clean clone in `/data/autofix/<id>` (no git worktree) and a brief:
   scenario, `run.jsonl` extract, screenshots, `AGENTS.md`, `CONTRIBUTING.md`.
3. The bench enforces the order: a test that fails is written first and the bench checks that
   it fails on `main`; then the fix; then `make test lint guard` and the original scenario with
   `--repeat 5`. If any step fails, no pull request: an issue with the diagnosis.
4. The pull request comes from `build-07-bot`, branch `bench/fix-<id>`, conventional commit, a
   `CHANGELOG.md` line under Unreleased when the change is user-facing, evidence in the body
   (screenshots, run folder link). No attribution line.
5. Never merged by the bench. An open pull request for the same `id` is updated, not
   duplicated. A pull request closed without merge puts its `id` on an ignore list for 14 days.

## 8. Reports

Private repository `bench-reports-07`, one folder per run, `<date>-<lane>/`:

| File | Content |
|---|---|
| `report.md` | One row per scenario: verdict, evidence (screenshot, log line, latency) |
| `run.jsonl` | Every step, timestamped, with API and database state before and after |
| `explore-<persona>.jsonl`, `.md` | Persona logs and summaries |
| `ui-score.json` | Grid scores per screen |
| `perf.json` | Family H measures |
| `shots/`, `video/` | Screenshots; videos in Git LFS |

`trends.json` at the root keeps one entry per night. One pinned issue, "Bench daily", gets a
morning summary: verdicts, pull requests opened, top three irritants.

Before every push of a run folder: a gitleaks scan, and a scan for health values outside the
seed fixtures. A match stops the push and opens an issue.

## 9. Testing the bench

`test/bench/lib/*.test.mjs` with `node --test`, no npm dependency: YAML parser, verdict and
quarantine rules, cost cap, replay, report scans, candidate selection. `make bench-test` joins
CI. Each scenario added is run red first against a build where its target is broken by hand
(documented in the scenario file), so a scenario that cannot fail is caught.

## 10. Rollout

Each step gets its own implementation plan and is useful on its own.

1. Infra: `deploy/bench/`, VM, ephemeral runner, no-fork guard. The VM runs the existing
   `e2e-docker` jobs for same-repository pull requests.
2. Bench core: orchestrator, stack, seed, drivers, families A to D, reports repository, `quick`
   and `nightly` lanes.
3. Grid and mechanical gates, families E to H, audit probes as scenarios, personas and `explore`.
4. Autofix: bugs first, then the design system migration screen by screen.

## 11. Open points for implementation

- The exact `data-testid` list comes from walking each console screen in step 2; adding them is
  part of that plan, one commit per screen.
- The `quick` lane replaces `e2e-docker` for same-repository pull requests only after it has run
  green next to it for seven days.
