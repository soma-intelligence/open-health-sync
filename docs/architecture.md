# Architecture

Open Health Sync is one Go binary, `ohs`, and one Postgres database with the TimescaleDB
extension. The binary runs up to three roles in one process or split across several.

```
 providers (OAuth pull, push notifications)      iOS apps (HealthKit)
              |                                         |
              v                                         v
   +------------------------- ohs binary --------------------------+
   | collect: OAuth, token refresh, pull scheduler, inbound hooks   |
   | api:     tenants, users, tokens, connect flow, uploads, reads, |
   |          MCP, health and metrics                               |
   |              |  raw file first, then a job row in Postgres     |
   | etl:     read raw -> connector Map -> canonical records ->     |
   |          units, validation, dedup, attribution -> Postgres     |
   +---------------------------------------------------------------+
```

## Roles

`OHS_ROLES` is a comma separated list, `api,collect,etl` by default.

| Role | Runs |
|---|---|
| `api` | The HTTP server: public REST API, upload endpoint, OAuth callback, inbound hooks, MCP, health and metrics. |
| `collect` | Background sync: pulls on push notifications within seconds, plus a backstop pull every 6 hours while notifications arrive and every hour when they do not; renews provider subscriptions that went silent; OAuth token refresh. See [background sync](background-sync.md). |
| `etl` | The ETL workers (two tiers, `standard` and `high_freq`, four jobs at a time each), the deletion worker (users, and one provider's data of a user), the outgoing [webhook](webhooks.md) sender, and the upkeep jobs described under Reliability. |

One process with all roles is the simplest deployment. To scale, run several `api` instances
behind a proxy and a separate `etl` process. The deletion worker lives in the `etl` role: a
deployment that runs `api` without `etl` anywhere never completes user deletions.

## Pipeline

1. **Capture.** A device upload (`POST /v1/ingest/apple-health`), a provider pull, or a
   provider notice a pull cannot fetch back (a deleted record) writes the payload to the raw
   store, verbatim, as gzip NDJSON, one data type per object. The key is
   `raw/<tenant>/<user>/<provider>/<yyyy-mm-dd>/<batch>_<part>.ndjson.gz`. A raw object is
   never rewritten.
2. **Queue.** In the same transaction as the `raw_objects` row, an `etl_jobs` row is inserted.
   Jobs are claimed with `FOR UPDATE SKIP LOCKED`.
3. **Map.** The ETL reads the object, parses each line and hands it to the owning connector's
   `Map`, a pure function that returns canonical records (see [data-model.md](data-model.md)).
4. **Process.** Units are converted to the storage unit of each quantity name, values are
   validated against plausible ranges, duplicates are dropped by content hash, and sources are
   attributed. The figures of sleep sessions, workouts and daily summaries are checked with the
   bands of the matching quantity names. A value outside its hard bounds, or a unit that cannot
   be converted, drops that sample or that figure only: the rest of the record is written, the
   record is kept in `failed_records` for a replay, and a record that lost a figure lists it
   under `quality_dropped` in its metadata. A value outside the soft bounds is written and
   flagged (`quality_flag: suspect` and `quality_note` in metadata). A bad time on a sleep,
   workout or day still parks the whole record: a time before 1990-01-01 UTC or more than
   48 hours ahead is refused on every record kind.
5. **Write.** A deletion the provider reported (`MapResult.Deletions`) is applied first: the
   stored rows of that provider record go (its sleep or workout with their children, and the
   samples stored under its id or `<id>_<suffix>`, found through an index on provider and
   external id), the daily summary figures it filled are cleared when the deletion names them,
   and a tombstone in `ohs_data.deleted_records` keeps any later copy of it from being written.
   A Replaceable sleep, workout or (opted in with `SupersedeMoved`) quantity sample whose start
   moved replaces the stored copy of the same provider record instead of adding a second one. Records go to the `ohs_data` hypertables. Daily totals for step count, energy,
   distance and flights are derived per user, provider and local day when the provider sent no
   daily summary of its own; steps, energy and distance a provider sends by the interval only are added up
   the same way, and never on top of a total of the day. The resting heart rate and the HRV (RMSSD) of a day
   are the mean of the records of the provider's best ranked source, dated by the day they end on; for HRV, a
   record of three hours or more counts alone and takes the shorter ones within three hours of it; a daily
   summary of the provider that lacks one of them gets a derived row with that figure alone. The local day comes from the sample's `timezone` metadata, else from the
   user's time zone, else it is the UTC day. A figure the provider sends with a date and no time
   zone (`DateOnly`) is moved to that date in the user's zone, from local midnight. The day sent
   again once the zone is known, or after it changed, replaces the stored copy, unless that copy
   came from a newer file. Several sources of one provider are merged record
   by record, by the rule of the merged view and the user's order of sources: the watch, then the
   phone where the watch has nothing. Two devices of one source that both count the day give the
   larger total, not their sum. Each record counts in its own local day; one that runs past
   midnight also hides those it overlaps on the other side, so a write derives the day beside it
   again when that changes. `metadata.totals` of a derived day holds, by quantity type, the total,
   how many records it counts and each source with its share. Sleep stages that come without a session (Apple
   Health) are grouped by the application that wrote them, then by night: a time in bed takes the
   stages of one application, every other one gets a session of its own, and two applications
   never share a session ([rules](connectors/apple-health.md#sleep)). The merged view lists a session
   without sleep only where no session with sleep covers it.
6. **Read.** The REST API and the MCP server read through one query layer that always filters on
   `tenant_id` and `user_id`.

Because the raw payload is the source of truth, a user can be re-processed from the raw store
after a mapper fix ([self-hosting](self-hosting.md#operating-notes) has the requeue recipe).

Some corrections need no raw file: the stored records hold what the new rule reads. A background
pass of the `etl` role applies those, the way old rows are sealed: one process at a time, one user
after another, resting so that it works half of the time at most. It works in transactions of one
month of a user (one day when the month is dense), under the locks the writer takes, and each one
stores how far it got (`ohs_sync.restates`) with its changes, so a pass that is cut goes on from
there and an upload can come at any moment. A user gets a pass when the rules of the binary are
newer than those applied last, when the order of sources is set, when a first time zone is set or
learnt, and when an operator runs `ohs admin restate --all`. It has three steps. `dates` moves the
figures stored for a date without a time zone to that date in the user's zone of today, computes the hours
and the days they leave and reach again, and keeps the copy captured last when a date is stored twice. The same `dates`
step repairs Withings activity spans around skipped midnights in the provider's zone. `worn` corrects the
clear mark that says a Health Connect record comes from a device worn on the body, and the sealed hourly
statistics of those hours. `days` derives the daily summaries again, one provider and month at a time, and
writes only those that change; it sends no webhook. With a data retention set, it leaves the oldest two or
three days as they are, since part of their samples may be gone; `dates` leaves the figures of those days too.
The code is `internal/etl/restate.go` and `internal/etl/restate_dates.go`.

## Storage

Three schemas:

- `ohs_core`: tenants, API keys, end users, user tokens, idempotency keys, deletion jobs.
- `ohs_sync`: connections with encrypted OAuth tokens, OAuth states, pull jobs and coverage,
  the sync log, inbound subscriptions, raw object registry, ETL jobs, how far the background pass
  over stored records got.
- `ohs_data`: the canonical tables (hypertables for time series, plain tables for sleep phases,
  workout tracks and the reference tables `quantity_codes` and `device_aliases`), plus
  `failed_records`.

A fourth, `ohs_hosted`, holds no table: it is what an instance run as a hosted service may show
[a forwarder of its read counts](observability.md#read-them-from-another-process).

Every row in `ohs_sync` and `ohs_data` carries `tenant_id` and `user_id`, except the two
reference tables. `quantity_samples`, the largest table, is compressed once a chunk is 30 days
old (about 7 times smaller on disk). Compression is a Timescale License feature, included in
the default `timescale/timescaledb` image; on an Apache-only build the migration leaves the
table uncompressed and everything else works the same. One continuous aggregate,
`quantity_hourly` (same license), keeps count, sum, min and max of quantity samples per user,
type, provider, source, unit and hour; `GET /v1/users/{id}/samples/stats` sums its hours into
local days and falls back to the samples when it is absent or the time zone has a
half-hour offset. The merged days of the types that add up do not read it: they come from the
daily summaries or from the merged samples. For steps, active and total energy, walking and
running distance and flights climbed, each day whose start and end match the user's zone uses
`/daily`. On other days it groups merged samples by the day they start in. Sealing stored
rows changes how the query opens the records, not which day or source it uses.

Duplicates are dropped on write. Most tables do it with a unique index on `(tenant_id,
user_id, content_hash, <time>)`. `quantity_samples` has no such index, because checking a unique
index on a compressed chunk decompresses whole batches: the writer reads the stored hashes of
the batch's time window for that user and inserts only the missing rows, under a per-user lock.

The raw store is a local folder (`OHS_RAW_STORE=file:///var/lib/ohs/raw`) or any S3 compatible
store (`s3://bucket?endpoint=...&region=...&path_style=true`). Writes are conditional (never
overwrite), which S3 stores must support through `If-None-Match`.

Secrets: API keys and user tokens are stored as SHA-256 hashes only. OAuth access and refresh
tokens are sealed with AES-256-GCM under `OHS_ENCRYPTION_KEY`, bound to
`tenant_id|user_id|provider` so a stolen ciphertext cannot be moved to another row. Each sealed
value names the key that sealed it, so the key can be rotated online
([key rotation](key-rotation.md)). Health records and raw objects are sealed per user by the
[health data vault](security-model.md#health-data-vault): rows under the user's data key, raw
objects at ingestion to the user's public keys, under keys wrapped by a root key (derived from
`OHS_ENCRYPTION_KEY` unless `OHS_VAULT_ROOT_KEY` or a KMS provider is set). Logs never contain
tokens, keys or health values. The
[security model](security-model.md) covers the trust boundaries, the mitigations and the
residual risks; [hardening.md](hardening.md) is the operator checklist.

## Tenancy and auth

A tenant is a customer of the instance with one or more API keys. An end user belongs to one
tenant. Your server holds a tenant key; your apps get short-lived user tokens scoped to one user
and to `upload`, `connect` or `read`. A user or object of another tenant reads as 404. See
[api.md](api.md).

## Connectors

A connector implements the contract in `internal/connector` and registers itself in `init()`.
Three kinds, and one connector may be several:

- `OAuthConnector`: the server pulls (`AuthorizeURL`, `Exchange`, `Refresh`, `Fetch`).
- `PushConnector`: the provider notifies (`HandleInbound`).
- `DeviceConnector`: an SDK uploads (`ParseUpload`).

A connector is enabled when its keys (`OHS_<PROVIDER>_CLIENT_ID` and so on) are set; a device
connector needs none. See [writing-a-connector.md](writing-a-connector.md).

## Reliability

- **Crash safety.** Ingest writes the raw file first, then the `raw_objects` and `etl_jobs`
  rows in one transaction. A crash between the two leaves an orphan raw object, which the
  orphan scanner queues. The scanner looks at the last 7 days only.
- **Retries.** A failed ETL job is retried with exponential backoff (30 s, doubling) and parked
  after 5 attempts. While the raw store or the key provider does not answer, a job waits a minute
  and tries again without using up an attempt, so an outage parks nothing however long it lasts.
  A claimed job that is not settled within 10 minutes is claimed again.
  While the database cannot be reached, a worker retries recording the outcome of its job
  (250 ms doubling to 10 s, for up to 5 minutes), so a database restart does not leave the
  jobs in flight running until that timeout.
  Parked jobs show in `parked_jobs` of the coverage report and need an operator.
- **Drainer.** Records that failed for a recoverable reason (mapping, unit, or a whole object
  that failed) are replayed once per process start, so a fixed binary picks them up after a restart.
  An object whose every line failed parse or validation is not one of them: it would fail the
  same way under any binary. Records
  that failed deterministically (parse, validation) are closed and kept for inspection.
- **Reconciler.** Reports what the pipeline lost or stalled on.
- **Rate limits.** A provider 429 defers that connection's job until `Retry-After`, without
  counting a failed attempt.
- **Re-authorization.** A refused refresh token marks the connection `needs_reauth`, visible in
  the API.
- **Retention.** `OHS_RETENTION_DAYS` prunes old rows and raw files; 0 keeps everything.
- **Deletion.** `DELETE /v1/users/{id}` is a hard delete of raw files and rows, run by a
  background worker that survives restarts.
