# API guide

[`api/openapi.yaml`](../api/openapi.yaml) is the source of truth: every route, parameter and
response shape. This guide explains how the pieces fit. Examples assume
`OHS=http://localhost:8080` and a tenant key in `KEY`.

A running server serves the description of its own version at `GET /openapi.yaml`, without
credentials and readable from any origin. Import `$OHS/openapi.yaml` by URL into Postman
(Import, Link), Insomnia or [editor.swagger.io](https://editor.swagger.io) (File, Import URL),
or render a local page with `npx @redocly/cli build-docs $OHS/openapi.yaml`. The server has no
documentation page of its own, so it never loads third party scripts next to health data.

## Credentials

Every call carries `Authorization: Bearer <secret>`.

| Secret | Looks like | Used by | Calls |
|---|---|---|---|
| Tenant API key | `ohs_sk_` + 43 characters | your server | tenant routes: users, tokens, connections, reads, time tags, app records, self reports, share links |
| User token | `ohs_ut_` + 43 characters | one end user's app | its own user only: uploads, self reports, lab results and writing time tags and app records (`upload`); the data lists, time tags, app records, lab results, MCP, the event stream and the user archive (`read`) |

The first key comes from `ohs admin tenant create --name <name>` (or `OHS_BOOTSTRAP_TENANT`,
which logs a key once on first start, or the browser [first-run setup](setup.md)). Both secrets are stored as SHA-256 hashes: a lost one
cannot be shown again. The connection routes (`/v1/users/{id}/connections...`) take the tenant key. The `connect` scope
exists but no route uses it yet.
A tenant key on an upload route, or a user token on a route that takes only a tenant key, gets 403. A user
token that names another user in the path gets 404.

A user token is minted for one active user with `POST /v1/users/{id}/tokens`:

```sh
curl -s -X POST $OHS/v1/users/$USER_ID/tokens -H "Authorization: Bearer $KEY" \
  -H 'Content-Type: application/json' -d '{"scopes":["upload","connect"],"ttl_seconds":3600}'
# {"id":"3fa1c0d29b7e4a15","token":"ohs_ut_...","expires_at":"...","scopes":["upload","connect"]}
```

The lifetime is one hour by default and at most 24 hours. A token whose only scope is `read`
may live up to 30 days (2592000 seconds) so a person can put it in their own agent
configuration. The response is `Cache-Control: no-store`; the token is shown once.

A token stops working before its expiry when it is revoked, when its user is deleted, or when
the API key that minted it is revoked or reaches its own expiry. `id` names the token without revealing it (the first 16
hex characters of its SHA-256 hash, also the `actor.id` of the audit log):

```sh
# One token, by the id its mint response gave: 204.
curl -s -X DELETE $OHS/v1/users/$USER_ID/tokens/3fa1c0d29b7e4a15 -H "Authorization: Bearer $KEY"
# Every token of the user (a lost phone, a sign out everywhere): {"revoked": 2}
curl -s -X DELETE $OHS/v1/users/$USER_ID/tokens -H "Authorization: Bearer $KEY"
```

Tokens minted before version 0.4.0 are tied to no key: they are revoked by these routes or by
their expiry, not by revoking a key.

An API key lives until it is revoked, unless it was created with an expiry:
`POST /v1/keys` with `{"expires_at": "2027-01-01T00:00:00Z"}` makes a key that is refused from
that time on, with the user tokens it minted. Key listings show `expires_at` (null for a key that does not expire).

### Key scopes

An API key holds scopes: what it may do in its tenant. A key created without scopes holds `*`,
everything, and so does every key created before version 0.4.0. Give a service only what it
needs:

```sh
# A key for a dashboard that reads users and their data, nothing else.
curl -s -X POST $OHS/v1/keys -H "Authorization: Bearer $KEY" \
  -H 'Content-Type: application/json' -d '{"scopes":["users:read","data:read"]}'
# {"id":"...","prefix":"ohs_sk_2dybB","scopes":["users:read","data:read"],"key":"ohs_sk_...", ...}
```

From a shell: `ohs admin key create --tenant <id> --scopes users:read,data:read`.

| Scope | Opens |
|---|---|
| `*` | Everything, the scopes added later included |
| `tenant:read` | `GET /v1/tenant`, `GET /v1/providers` |
| `users:read` | `GET /v1/users`, `GET /v1/users/{id}`, the user's consents and their history |
| `users:write` | `POST /v1/users`, `PATCH /v1/users/{id}`, `PUT` and `DELETE /v1/users/{id}/consents/{provider}` |
| `tokens:write` | Minting and revoking user tokens (`/v1/users/{id}/tokens`) |
| `data:read` | Every read of health data: the lists, statistics, coverage, ECG, time tags, app records, source priorities, FHIR, Open mHealth, `/mcp`, and one user's event stream (`GET /v1/users/{id}/events/stream`) |
| `data:write` | Uploads (`/v1/ingest/...` with a user token), self reports, creating, changing and deleting time tags, writing app records, `PUT /v1/users/{id}/source-priorities` |
| `data:delete` | `DELETE /v1/users/{id}`, `DELETE /v1/users/{id}/data/{provider}`, `GET /v1/deletions/{job_id}` |
| `connections:read` | A user's connections, freshness and sync runs, and the tenant's pipeline (`GET /v1/pipeline...`) |
| `connections:write` | Starting, deleting and syncing a connection, connect sessions, retrying sync runs and processing jobs |
| `webhooks:read` | Webhook endpoints and their deliveries, and the tenant's event stream (`GET /v1/events/stream`) |
| `webhooks:write` | Creating, changing, deleting and testing endpoints, rotating secrets, retrying and replaying deliveries |
| `exports:read` | `GET /v1/users/{id}/exports/{dataset}`, `GET /v1/users/{id}/archive`, listing and reading share links |
| `exports:write` | Creating and revoking share links |
| `keys:read` | `GET /v1/keys` |
| `keys:write` | `POST /v1/keys`, `DELETE /v1/keys/{key_id}` |
| `audit:read` | `GET /v1/audit` |
| `admin:read` | Every `GET` under `/v1/admin`, on a key of an instance admin tenant |
| `admin:write` | Every other route under `/v1/admin`, on a key of an instance admin tenant |

The rules:

- Every route that takes a credential needs exactly one scope. The OpenAPI description names it
  on each operation as `x-required-scope`.
- A `:write` scope also grants the `:read` of the same resource: `webhooks:write` lists
  webhooks. `data:delete` grants nothing else.
- A key without the scope of a route gets 403 with a `detail` that names it
  (`this endpoint needs the scope users:read, which this API key does not hold`). The refusal is
  in the [audit log](audit-log.md) with `missing_scope` in `detail`.
- `POST /v1/keys` without `scopes` gives the new key the scopes of the calling key. With
  `scopes`, each one must be granted by the calling key, else 403: `keys:write` alone is not a
  way to full access. The scopes of a key never change; make a new key and revoke the old one.
- A user token never does more than the key that minted it. Minting needs `tokens:write`, and
  `data:write` for the token scope `upload`, `connections:write` for `connect`, `data:read` for
  `read`. Each call made with the token is checked against that key's scopes as well: a `read`
  token downloads the user archive only if its key holds `exports:read`. A token tied to no key
  (minted before version 0.4.0) has no such limit.
- `/mcp` needs `data:read`. Its tools `list_users` and `list_connections` answer under that
  scope too.
- `GET /v1/tenant` shows the scopes of the key in use (`key.scopes`), and key listings show the
  scopes of each key.

### Rate limit

Every route that takes a credential is rate limited per credential: an API key by itself, the
user tokens of one user together. The default is 200 requests a second with bursts of 2,000,
far above what a backend or a device sends; over it the answer is 429 with a problem body and
`Retry-After` in seconds, and nothing was done. An operator changes or turns off the two
limits with `OHS_RATE_LIMIT_API` and `OHS_RATE_LIMIT_AUTH_FAILURES`
([self-hosting.md](self-hosting.md#rate-limits)). The buckets are in memory and per process:
with several replicas each counts on its own, so the ceiling of a credential is the limit
times the replicas it reaches. A client address that presents 60 refused keys or tokens in a
row (then one a second) gets 429 instead of 401 for its next refused ones, until the delay in
`Retry-After` has passed. A request with a valid key or token is never refused for that,
whatever else came from its address.

### Caching and compression

Every response to a request that takes a credential carries `Cache-Control: no-store`: health
data must not sit in a shared cache or a browser cache. JSON, NDJSON, FHIR, CSV and YAML
responses of 1 KiB and more are gzipped when the request says `Accept-Encoding: gzip`; exports
keep streaming while compressed. Parquet files and zip archives are sent as they are. Every
response carries `Vary: Accept-Encoding`. `OHS_COMPRESSION=false` turns compression off, for an
instance behind a reverse proxy that compresses.

## Conventions

- **JSON and time.** Bodies are JSON. Times are RFC 3339 in UTC. Values are in the storage
  unit of their quantity name, see [data-model.md](data-model.md).
- **Lists** answer `{"data": [...], "next_cursor": "..." | null}`, oldest first. Pass
  `next_cursor` back as `cursor` until it is null. `limit` defaults to 100 and is at most 1000;
  a larger value is a 400. The data lists that take `order` (see
  [reading data](#reading-data)) answer newest first with `order=desc`.
- **Time windows** (`start`, `end`) are half open: `start <= time < end`. Both take an RFC 3339
  time or a `YYYY-MM-DD` date (midnight UTC). `end` must not be before `start`.
- **Errors** are RFC 9457 `application/problem+json`:
  `{"type":"about:blank","title":"Bad Request","status":400,"detail":"..."}`.
  A user, workout or sleep session of another tenant is a 404, never a 403. A 401 carries
  `WWW-Authenticate: Bearer`. When the instance cannot reach its database (Postgres restarting,
  out of connections) a call answers 503 with `Retry-After` in seconds: send the same request
  again then. A 500 is a fault worth reporting with its `request_id`.
- **Text.** A path, a query parameter (name or value) or a JSON string must be UTF-8 without a
  NUL character (`%00`, `\u0000`): the database cannot store either. A path or query that breaks
  this is a 400 before authentication; a JSON body that holds a NUL is a 400 naming the field.
  Invalid UTF-8 inside a JSON string is replaced by U+FFFD, as JSON decoders do.
- **Request ids.** Every response carries `X-Request-Id`, and a problem body repeats it as
  `request_id`. Send your own `X-Request-Id` (1 to 128 letters, digits, `-`, `_`, `.`) to have
  it kept, for example your proxy's. Every log line about the call carries it as `request_id`,
  so quote it when you ask the operator about a failed call.
- **Trace context.** When the operator has turned tracing on, a W3C `traceparent` header is
  honoured: the instance's span for the call joins your trace. Without tracing it is ignored,
  and nothing is added to the response either way. See [observability.md](observability.md).
- **Idempotency.** Send `Idempotency-Key` (1 to 255 characters) on `POST /v1/users`,
  `POST /v1/users/{id}/tags` or `POST /v1/users/{id}/self-reports`. A retry with the same key and request within
  24 hours gets the first response back with `Idempotent-Replayed: true`. The same key with a
  different request is a 422; a retry while the first call still runs is a 409. Other routes
  ignore the header (token minting would have to store the token, and each connect call mints a
  fresh state); uploads are idempotent by their own headers.

## Users

```sh
curl -s -X POST $OHS/v1/users -H "Authorization: Bearer $KEY" \
  -H 'Content-Type: application/json' -d '{"external_ref":"customer-42"}'
```

`external_ref` is your own identifier, unique per tenant (a second user with the same one is a
409); it may be omitted. `GET /v1/users` pages through the tenant's users (`?external_ref=` keeps the one user with
exactly that reference), `GET /v1/users/{id}` returns one.

A user has a time zone, `timezone` (an IANA name such as `Europe/Paris`, or null), with
`timezone_source` saying where it came from. It is the zone of the local day of a sample that
carries no zone of its own, as the cloud sources that report instants only send them (Eight
Sleep, Suunto): the daily totals take the sample's zone, then the user's, then UTC.

- Set it when you create the user (`{"external_ref":"customer-42","timezone":"Europe/Paris"}`)
  or later with `PATCH /v1/users/{id}` and `{"timezone":"Europe/Paris"}`; `{"timezone":null}`
  clears it. A zone set this way is `explicit`. A name that is not an IANA zone is a 400.
- Left unset, it is learnt: when an Apple Health or Health Connect upload carries a zone, the
  zone of its latest record becomes the user's (`learnt`), and later uploads keep it current. A
  backfill of older records does not move it, and an `explicit` zone is never replaced.
- It applies to what is written from then on. A stored sample keeps the day it was attributed
  to (its zone is stored with it), so after a change the days written before still follow the
  zone they were written in.
- `samples/stats` counts in this zone when it gets no `tz`, then in UTC. The days move when the
  zone does.

`DELETE /v1/users/{id}` answers 202 with a `job_id`. The user's status becomes `deleting` at
once: reads return 404 and the user's tokens stop working, so uploads get 401 (410 only for an
upload whose token was accepted just before the deletion started). A stored `Idempotency-Key`
response that created the user is deleted with them. A background job then revokes provider connections (best
effort; a grant that another user of this server shares through the same provider account is kept
until the last of them goes), deletes the user's raw files and every row, then the user.

`GET /v1/deletions/{job_id}` reads that job with the same tenant key (another tenant's job is a
404). Poll it until `status` is `done`:

```json
{
  "job_id": "5f0c2b8e-8d1a-4c3e-9a57-0b6f1d2e3a4b",
  "user_id": "0d9e7c1a-2b3f-4e5d-8a6b-7c8d9e0f1a2b",
  "status": "done",
  "created_at": "2026-03-01T14:31:02Z",
  "finished_at": "2026-03-01T14:31:06Z"
}
```

`status` is `pending`, `running`, `done` or `failed`; `finished_at` is null until the job ends.
`provider` is null for a user deletion and names the provider for the erasure of one provider's
data (below).

### Erasing one provider's data

Some providers' terms ask that a user's data from them be erased when the user disconnects them.
Two routes do it, each answering 202 with a `job_id` that `GET /v1/deletions/{job_id}` reads
like a user deletion:

- `DELETE /v1/users/{id}/connections/{provider}?delete_data=true` disconnects the provider as a
  plain disconnect does, then erases its data. Without `delete_data` (or with `false`) the
  answer is still 204 and the data already collected is kept, as before.
- `DELETE /v1/users/{id}/data/{provider}` erases a provider's data without touching any
  connection: for device providers (`apple_health`, `health_connect`), which have no
  connection, and for a provider already disconnected. A provider the user is still connected
  to is a 409 (disconnect it with `delete_data=true`); a provider unknown to this build is a 404.

The job deletes everything of that user and provider: the normalized records (samples, sleep
sessions and phases, workouts with their routes and track summaries, nutrition, ECG recordings
and voltages, heartbeat series, daily summaries, observations), the provider's tombstones, the
raw files and their rows, failed records, ETL and pull jobs, pull coverage, the sync log, push
subscriptions, unused consent states and the disconnected connection itself. Daily summaries are
kept per provider, so the other providers' summaries need no recompute. The user, their other
providers and their [order of sources](#several-sources-of-one-metric-the-merged-view) stay. Asking again while the job runs returns the same job.

Until the job is done the provider cannot be connected again (409) and its uploads for the user
are refused (409, nothing kept); afterwards new data is accepted as usual. Re-processing old raw
objects cannot bring the data back, since the raw files and their registry rows are gone, and a
pull still running when the job is due delays it until the pull ends. The `data.erased`
[webhook](webhooks.md) announces the end.

## Connecting a provider

`GET /v1/providers` lists the connectors enabled on this instance, with their display `name`
and how they work: `oauth` (the server pulls), `push` (the provider notifies), `device` (an SDK
uploads). `data_types` says what each one delivers: the record kinds it writes (`sample`,
`sleep`, `workout`...) and then the quantity names it can produce (`heart_rate`...), as listed in
[connectors/README.md](connectors/README.md#what-each-connector-delivers). An instance admin turns providers on and saves their keys from the
[console](console.md), or with the `OHS_<PROVIDER>_*` environment variables.

For an OAuth provider, your server asks for a consent URL and sends the user there:

```sh
curl -s -X POST $OHS/v1/users/$USER_ID/connections/withings -H "Authorization: Bearer $KEY" \
  -H 'Content-Type: application/json' -d '{"redirect_uri":"https://app.example.org/connected"}'
# {"authorize_url":"https://account.withings.com/oauth2_user/authorize2?..."}
```

After consent the provider calls `GET /oauth/{provider}/callback` on Open Health Sync, which
sends the user to `redirect_uri?status=connected&provider=withings` (`status=error` on failure).
Without a `redirect_uri` the user sees a small built-in result page. `redirect_uri` must be an
absolute https URL (http is allowed for localhost). The `state` of a consent link is single use
and expires after 10 minutes.

To skip building this UI, create a connect session with `POST /v1/users/{id}/connect-sessions`
and send the user to the link it returns: Open Health Sync serves a page that lists the providers
with the user's status and starts the same consent flow. See
[hosted connection page](connect-page.md).

`GET /v1/users/{id}/connections` shows each connection's `status` (`active`, `needs_reauth`,
`disconnected`), `last_sync_at`, `initial_backfill_at` and `health` (whether it syncs, why not,
and whether the user must `reconnect` or you only `wait`). A connection in `needs_reauth` needs
the user to go through consent again. `GET /v1/users/{id}/sync-runs` is the history of its pulls,
with the provider's error when one failed, and `POST /v1/users/{id}/connections/{provider}/sync`
pulls it now. A run that gave up is `failed`: `POST /v1/users/{id}/sync-runs/{run_id}/retry`
queues it again with fresh attempts (202 with the run; 409 when it did not fail or another run
already covers its window), and `POST /v1/users/{id}/connections/{provider}/sync-runs/retry`
queues every failed run of the connection (202 with `{"retried": n}`). See
[background sync](background-sync.md#cloud-providers) and
[sync history and connection health](sync-health.md). `DELETE /v1/users/{id}/connections/{provider}` revokes the
grant (best effort, unless another connection on this server uses the same provider account:
then the grant stays until the last of them is disconnected) and stops pulling; data already collected is kept, unless you add
`?delete_data=true`, which also erases it (see [erasing one provider's data](#erasing-one-providers-data)).

`GET /v1/users/{id}/freshness` says how up to date each source of the user is, Apple Health
uploads included: `synced_through`, `lag_seconds`, the last provider notification, the next
pull, the last error, and a `state` (`fresh`, `stale`, `failing`, `syncing`, `needs_reauth`,
`disconnected`). Show it in your app, or alert on it. See [background sync](background-sync.md).

## Uploading device data

`POST /v1/ingest/apple-health` takes one gzip NDJSON part with a user token that has the `upload`
scope. The contract (headers, size, idempotency) is in
[connectors/apple-health.md](connectors/apple-health.md). `POST /v1/ingest/health-connect` takes
Android Health Connect records the same way; its line format is in
[connectors/health-connect.md](connectors/health-connect.md). `POST /v1/ingest/xiaomi` takes the
rows of a Mi Fitness data copy, as `ohs import mi-fitness` writes them
([connectors/xiaomi.md](connectors/xiaomi.md)). `POST /v1/ingest/activity-files` takes one FIT, GPX
or TCX activity file per part, base64 on one line, as `ohs import files` sends them
([connectors/activity-files.md](connectors/activity-files.md)). `POST /v1/ingest/bluetooth` takes
the values standard Bluetooth health devices send, one per line in hex with the time they arrived,
as `ohs-bridge` and the Swift and Kotlin SDKs send them; the server decodes them
([connectors/bluetooth.md](connectors/bluetooth.md)). The routes share the limit of
uploads in flight.

## Reading data

All reads are `GET /v1/users/{id}/<resource>` with a tenant key, paged as above.

| Resource | Filters | Ordered by |
|---|---|---|
| `samples` | `type` (required), `start`, `end`, `view`, `order` | `start_date` |
| `samples/stats` (0.2.0 and later) | `type`, `start`, `end` (required), `interval`, `tz`, `provider`, `view` | interval, not paged |
| `category-samples` | `type` (optional), `start`, `end`, `view`, `order` | `start_date` |
| `sleep` | `start`, `end`, `view`, `order` | `bedtime_start` |
| `sleep/{session_id}/phases` | `start`, `end`, `order` | `start_date` |
| `workouts` | `type` (activity, optional), `start`, `end`, `view`, `order` | `start_date` |
| `workouts/{workout_id}/route` | `start`, `end`, `order` | `timestamp` |
| `nutrition` | `start`, `end`, `order` | `start_date` |
| `daily` | `start`, `end` (compared as dates), `view`, `order` | `date` |
| `rr-intervals` | `series_id`, `start`, `end` | `timestamp` (the beat) |
| `hrv` | `series_id`, `start`, `end` (the series' first beat) | the series' first beat |
| `menstrual-cycles` | `start`, `end` (compared as dates, on the cycle's start) | `start_date` |
| `ecg` | `start`, `end`, `order` | `start_date`, metadata only ([ECG recordings](#ecg-recordings)) |
| `ecg/{ecg_id}` | none | one recording with its samples, not paged |
| `labs` | `code`, `analyte`, `report`, `start`, `end` | `collected_at` ([lab results](#lab-results)) |
| `labs/reports/{report_id}` | none | one lab report with its results, not paged |
| `coverage` | `provider`, `start`, `end` | not paged |
| `twin/daily`, `twin/glucose`, `twin/accuracy` | `tz`; for glucose `meal_carbs`, `meal_in` | not paged: forecasts of the user's own figures and how right past ones were, when `OHS_TWIN` is on ([twin.md](twin.md)) |

`view` is `merged` (the default) or `all`; see
[the merged view](#several-sources-of-one-metric-the-merged-view).

The `phase` of a sleep phase is `deep`, `rem`, `light`, `asleep` or `awake` (a phone's `in_bed` marker
is also kept as it comes). `asleep` is sleep the source did not split into stages: it counts in
`total_sleep_seconds` and in none of `deep_sleep_seconds`, `rem_sleep_seconds` and `light_sleep_seconds`.
Older versions stored it as light sleep. A night of Apple Health or Health Connect stored that way is read the
same way as a new one when its source has neither deep nor REM sleep in the 28 days around it: its
`light_sleep_seconds` is 0 and its light phases are served as `asleep`. So are the light phases of a Fitbit or
Health Connect night whose session has a total and no light, deep or REM sleep.

The `id` of a sleep session is stable while its night is. HealthKit sends a night in pieces, and an Apple
Health session can get another `id` when more of the night arrives: its stages then moved to another
session. Read the night again by its dates rather than keep the `id` of a recent one.

The `type` of `workouts` is the listed name of a sport: `american_football`, `archery`,
`australian_football`, `badminton`, `barre`, `baseball`, `basketball`, `bowling`, `boxing`,
`climbing`, `cooldown`, `core_training`, `cricket`, `cross_country_skiing`, `cross_training`,
`curling`, `cycling`, `dance`, `disc_sports`, `downhill_skiing`, `elliptical`, `equestrian_sports`,
`fencing`, `fishing`, `fitness_gaming`, `flexibility`, `functional_strength_training`, `golf`,
`gymnastics`, `hand_cycling`, `handball`, `high_intensity_interval_training`, `hiking`, `hockey`,
`hunting`, `jump_rope`, `kickboxing`, `lacrosse`, `martial_arts`, `mind_and_body`, `mixed_cardio`,
`other`, `paddle_sports`, `pickleball`, `pilates`, `play`, `preparation_and_recovery`,
`racquetball`, `rowing`, `rugby`, `running`, `sailing`, `skating_sports`, `snow_sports`,
`snowboarding`, `soccer`, `social_dance`, `softball`, `squash`, `stair_climbing`, `step_training`,
`surfing_sports`, `swim_bike_run`, `swimming`, `swimming_open_water`, `table_tennis`, `tai_chi`,
`tennis`, `track_and_field`, `traditional_strength_training`, `transition`, `underwater_diving`,
`volleyball`, `walking`, `water_fitness`, `water_polo`, `water_sports`, `wheelchair_run_pace`,
`wheelchair_walk_pace`, `wrestling`, `yoga`. A workout stored under an older name (`rowing_machine`,
`stairs`, `mixed_metabolic_cardio_training` and the like) is served under the listed one, and a
filter on either name finds it. A name that is not listed is kept as it comes, lowercased.

`order` is `asc` (the default, oldest first) or `desc` (newest first; records that share a time
come by id, descending). The cursor follows the order, so keep the same `order` when you pass
`next_cursor` back. The latest 8 workouts of November:

```sh
curl -s "$OHS/v1/users/$USER_ID/workouts?start=2026-11-01&end=2026-12-01&order=desc&limit=8" \
  -H "Authorization: Bearer $KEY"
```

`menstrual-cycles` answers `order=desc` with a 400: cycles are derived oldest first.
`rr-intervals` and `hrv` take no `order`.

`samples` answers 400 when `type` is not a quantity type of the catalog (a typo such as
`heartrate`), so a wrong name is not mistaken for missing data. The names are listed in
[data-model.md](data-model.md) and by the MCP tool `list_quantity_types`.

`samples/stats` gives count, sum, mean, min and max per `hour` or per local `day` (the default) in
the IANA zone `tz` (default the user's time zone, then UTC). In the merged view (the default) there
is one row per interval and nothing counts twice:

- The days of `step_count`, `active_energy_burned`, `total_energy_burned`,
  `distance_walking_running` and `flights_climbed` use `/daily` when both boundaries of
  that date match the user's zone. `provider` is the source that `/daily` names,
  `source` is empty, and `count`, `min` and
  `max` are those of the records behind the total. A day that the provider summed up itself, or whose
  records are not known, counts as one value.
- The days of the other types that add up (minutes of activity, other distances, intraday counts,
  insulin), and of those five when either boundary differs, are the sum of the merged records, those
  `samples` lists, by the day they start in. `provider` and `source` are the best ranked of the day.
  Only samples of the requested type count here. A summary alone cannot be split across new
  boundaries. For Fitbit data stored only as intervals, request `step_count_intraday` rather
  than `step_count` when the boundaries differ.
- Everything else, and every hour, comes from one source per interval, as `samples` ranks them, with
  one exception when the statistics come from the hourly aggregate. On an instance without the vault,
  or for rows it has not sealed yet, a ring or a band known by its device type alone (Health Connect)
  does not count as worn in that aggregate, so a phone of the same source can be kept instead.

With `view=all` there is one series per provider, source and unit. A phone and a watch that both
count steps stay two series: do not add them up. A year of daily heart rate is one call:

```sh
curl -s "$OHS/v1/users/$USER_ID/samples/stats?type=heart_rate&interval=day&tz=Europe/Paris&start=2026-01-01&end=2027-01-01" \
  -H "Authorization: Bearer $KEY"
```

```json
{
  "type": "heart_rate", "interval": "day", "tz": "Europe/Paris",
  "start": "2026-01-01T00:00:00+01:00", "end": "2027-01-01T00:00:00+01:00", "truncated": false,
  "buckets": [
    { "start": "2026-01-01T00:00:00+01:00", "provider": "apple_health", "source": "com.apple.health",
      "unit": "count/min", "count": 1412, "sum": 98840, "avg": 70, "min": 48, "max": 151 }
  ]
}
```

With TimescaleDB's continuous aggregates (the default image) the rows of one source come from an
hourly aggregate, so long ranges stay fast; without them it computes the same answer from the
samples. Data written for a past hour, such as an imported history, then shows in the statistics
within about 5 minutes. The days that are a sum of merged records read those records, so a long
range of an intraday type takes longer.

```sh
curl -s "$OHS/v1/users/$USER_ID/samples?type=heart_rate&start=2026-03-01&end=2026-03-02&limit=500" \
  -H "Authorization: Bearer $KEY"
```

```json
{
  "data": [
    {
      "id": 1,
      "type": "heart_rate",
      "value": 72.5,
      "unit": "bpm",
      "start_date": "2026-03-01T14:30:00Z",
      "end_date": "2026-03-01T14:30:00Z",
      "source_name": "Apple Watch",
      "source_bundle_id": "com.apple.health.ABC",
      "device_model": "Watch",
      "product_type": "Watch7,1",
      "external_id": "",
      "is_primary_source": false,
      "was_user_entered": false,
      "metadata": {
        "device": "Apple Watch",
        "timezone": "Europe/Paris",
        "HKTimeZone": "Europe/Paris",
        "sourceName": "Apple Watch",
        "original_unit": "count/min",
        "original_value": 72.5,
        "sourceBundleId": "com.apple.health.ABC"
      },
      "provider": "apple_health",
      "source": "apple_health",
      "device": "Apple Watch",
      "ingested_at": "2026-03-01T14:31:02.418Z"
    }
  ],
  "next_cursor": null
}
```

This is the heart rate line of [connectors/apple-health.md](connectors/apple-health.md#line-formats)
read back. `metadata` keeps the provider fields as sent, plus `timezone` and the value and unit
before conversion.

Every record carries its provenance: `provider` (the integration it came through), `source` (the
vendor that produced it, when known), `device` and `ingested_at`. The quantity names and their
units are listed in [data-model.md](data-model.md). The ETL derives step, energy and distance
totals per provider and local day from samples when a provider sends no daily summary of its
own. The local day is the day in the sample's own time zone, else in the [user's](#users), else
in UTC. Several sources of one provider are merged record by record, as below, and never added:
the watch, then the phone where the watch has nothing. `rr-intervals` serves the beat-to-beat intervals of heartbeat series and `hrv` the HRV
derived from each series; the rules are in [hrv.md](hrv.md).

### Several sources of one metric: the merged view

A user often has several sources for one metric: a ring and a watch both record the night, a
phone and a watch both count steps, a sample arrives directly and again through an aggregator.
Every source's records are stored as received. The reads (`samples`, `category-samples`,
`sleep`, `workouts`, `daily` and the FHIR search) default to `view=merged`, which lists a record
only when no better ranked source has a matching record, so a sum or an average counts nothing
twice. `view=all` lists every stored record.

Two records of one metric match when they are close in time, judged per kind of metric:

| Kind | Example metrics | Match when |
|---|---|---|
| counts | `step_count`, `active_energy_burned`, distances | the intervals overlap (a day total overlaps the whole day) |
| readings | `heart_rate`, `oxygen_saturation`, `respiratory_rate`, blood pressure | within 5 minutes |
| nightly or daily figures | `resting_heart_rate`, `hrv_rmssd`, `hrv_sdnn`, scores | within 12 hours |
| body measurements | `body_mass`, `body_fat_percentage`, `body_temperature` | within an hour |
| sessions | sleep sessions, workouts | they share at least half of the shorter one (a nap beside the night stays) |
| anything else | | the intervals overlap |

Sources are ranked by their `source` (the vendor; the provider when unknown). Inside one source,
a stream worn on the body (a watch, a ring, a band) ranks before the others (a phone); a remaining
tie goes to the provider name, so a sample seen twice is listed once. The device type says what is worn
when the source sends one (`device_type` in `metadata`); without it, a name with "watch" in it is, and so is
everything from Garmin, Oura, Polar, Ultrahuman and WHOOP. Oura and WHOOP are known as worn when
they are the record's own source. The same data that reaches the server through Apple Health has the
source `apple_health`, and only a name with "watch" in it is worn there. A sleep session that holds
no sleep, such as the time in bed of a phone, ranks after every one that holds some, whatever the
order of sources. A sleep session or a workout that is left out covers no other one. The order of
sources is resolved per metric, most specific first: the user's order for the metric, for its group
(`activity`, `heart`, `recovery`, `body`, `sleep`, `workouts`), for every metric (`*`), then the
built-in order of the group, which names every connector of a device or a service. A source missing
from an order, such as a Health Connect application the server does not know, ranks after every
listed one.

```bash
curl -s -X PUT "$OHS/v1/users/$USER_ID/source-priorities" -H "Authorization: Bearer $OHS_KEY" \
  -H 'Content-Type: application/json' \
  -d '{"priorities": {"sleep": ["oura", "whoop"], "step_count": ["apple_health"]}}'
```

The answer, like `GET .../source-priorities`, holds the user's `priorities` and the built-in
`defaults`. `{"priorities": {}}` goes back to the defaults.

In the merged view `daily` holds one summary per local day. Each figure comes from the best
ranked source that has it, and `sources` names that source per figure:

```json
{"date": "2026-03-02", "step_count": 10000, "readiness_score": 80, "resting_hr": 50,
 "sources": {"step_count": "apple_health", "readiness_score": "oura", "resting_hr": "whoop"}, ...}
```

`id`, the provenance and `metadata` are those of the day's best ranked row. With `view=all`,
`daily` holds one row per provider and day, and a second one when the server fills the resting heart
rate or the HRV that the provider's own summary lacks.

A row the server added up itself has `derived: true` in `metadata`, and `totals` there says what each
total is made of, by quantity type:

| Field | What |
|---|---|
| `value` | the total, in the unit of the type |
| `records` | how many records it counts |
| `min`, `max` | the smallest and the largest of them |
| `sources` | each source with `source`, `source_name`, `source_bundle_id`, `device_id`, `product_type`, `device_type`, `worn` and `share`, its part of the total from 0 to 1, the largest first. What a source did not send is left out |
| `measured` | the total without what a person typed by hand. Left out when nothing typed bears on the day |
| `unknown` | true when a counted record does not say whether it was typed |

Some sources send steps, active energy and walking distance by the interval (`step_count_intraday`,
`active_energy_burned_intraday`, `distance_walking_running_intraday`). A day for which a provider sent no
total of the type is the sum of its interval records, under the name of the total (`step_count`) in `totals`.
The two are never added.

`resting_hr` and `hrv_avg_ms` of a row the server wrote are the mean of the `resting_heart_rate` and
`hrv_rmssd` records of the day, those of the best ranked source of the provider alone. `figures` in
`metadata` says for each how many `records` it is the mean of and from which `source`. A record belongs to
the date its provider gives it, else to the local day it ends on, so a night belongs to the day of waking.
`hrv_avg_ms` is an RMSSD: `hrv_sdnn` never fills it ([hrv.md](hrv.md)). When that source has an `hrv_rmssd`
record of three hours or more on the day, the figure of a night or of a day, `hrv_avg_ms` is the mean of such
records alone, not of the readings of a few minutes. A reading inside such a record, or within three hours of
it, makes no figure on another day either, unless its provider names its date.

The order of sources is applied when the row is written. A new order writes the user's days again, in the
background, and sends no webhook for them.

`menstrual-cycles` is derived at read time from the `menstrual_flow` category samples of every
provider: each cycle's start day, its period's flow days (the heaviest flow of each local day,
with the providers that recorded it) and, once the next period is recorded, its length. The
latest cycle is open, with `end_date` and `cycle_length_days` null. Nothing is predicted. The
rules (local days, gaps inside a period, the read limit) are in
[menstrual-cycles.md](menstrual-cycles.md).

### ECG recordings

`GET /v1/users/{id}/ecg` lists the user's ECG recordings (Apple Watch through Apple Health,
Withings) by start time, metadata only. `GET /v1/users/{id}/ecg/{ecg_id}` returns one recording
with its voltage samples. Both take a tenant key, like every read.

```sh
curl -s "$OHS/v1/users/$USER_ID/ecg/12" -H "Authorization: Bearer $KEY"
```

```json
{
  "id": 12,
  "start_date": "2026-03-01T08:00:00Z",
  "end_date": "2026-03-01T08:00:30Z",
  "classification": "sinus_rhythm",
  "classification_value": 1,
  "symptoms_status": "none",
  "average_heart_rate": 64,
  "sampling_frequency_hz": 512,
  "number_of_measurements": 15360,
  "metadata": { "timezone": "Europe/Paris" },
  "provider": "apple_health",
  "source": "apple_health",
  "device": null,
  "ingested_at": "2026-03-01T09:15:30.25Z",
  "samples": {
    "count": 15360,
    "truncated": false,
    "offsets_s": [0, 0.001953125, 0.00390625],
    "voltages_uv": [12.5, 14.25, 20]
  }
}
```

The arrays are cut to three values here. `offsets_s` is the time of each sample from
`start_date`, in seconds; `voltages_uv` the voltage of the same sample, in microvolts, single
lead. Both are as stored, in offset order. One read returns at most 100000 samples (an Apple
Watch recording holds about 15360, a Withings one about 9000); `truncated` is true when more are
stored.

`classification` is the label the recording device or its app gave the recording, in its
maker's vocabulary, passed through as recorded. Open Health Sync does not compute, check or
interpret it. `classification_value` keeps the stored integer.

| Provider | `classification_value` | `classification` |
|---|---|---|
| `apple_health` | HealthKit's `HKElectrocardiogram.Classification`: 0, 1, 2, 3, 4, 5, 6, 100 | `not_set`, `sinus_rhythm`, `atrial_fibrillation`, `inconclusive_low_heart_rate`, `inconclusive_high_heart_rate`, `inconclusive_poor_reading`, `inconclusive_other`, `unrecognized` |
| `withings` | the recording's AFib result: 0, 1, 2 | `negative`, `positive`, `inconclusive` |

Another value is served with `classification` null. `symptoms_status` is HealthKit's: `not_set`,
`none` or `present` (Withings recordings are `not_set`).

Recordings are the `ecg` consent category: revoking it deletes the provider's recordings and
their samples. The same recordings are FHIR Observations with the waveform as `SampledData`
([fhir.md](fhir.md#ecg-recordings)), the MCP tool `get_ecg_recordings` lists them and
summarizes one without its samples, and `exports/ecg` and the user archive hold them
([exports.md](exports.md)).

### Nutrition logs

`GET /v1/users/{id}/nutrition` lists food and drink entries, from Apple Health (dietary samples
and food entries) and Health Connect (`Nutrition` and `Hydration` records). Seven nutrients have
their own field; every other one is in `nutrients`, by name. Each nutrient has one unit, whatever
the source: the mappers convert to it and refuse a value whose unit does not convert.

| Nutrients | Unit |
|---|---|
| `energy_kcal` (energy consumed), `nutrients.energy_from_fat` | kcal |
| `protein_g`, `carbs_g`, `fat_g`, `fiber_g`, `sugar_g`; `nutrients.fat_saturated`, `fat_monounsaturated`, `fat_polyunsaturated`, `fat_unsaturated`, `fat_trans` | g |
| `sodium_mg`; `nutrients.cholesterol`, `caffeine`, `calcium`, `chloride`, `copper`, `iron`, `magnesium`, `manganese`, `phosphorus`, `potassium`, `zinc`, `niacin`, `pantothenic_acid`, `riboflavin`, `thiamin`, `vitamin_b6`, `vitamin_c`, `vitamin_e` | mg |
| `nutrients.biotin`, `chromium`, `folate`, `folic_acid`, `iodine`, `molybdenum`, `selenium`, `vitamin_a`, `vitamin_b12`, `vitamin_d`, `vitamin_k` | mcg |
| `nutrients.water` | mL |

`meal_type` is `breakfast`, `lunch`, `dinner`, `snack` or null. Rows written before 0.2.0 may
hold `nutrients` in the unit the upload gave (an Apple Health food entry also kept its core
masses unconverted); erasing the provider's data and importing again rewrites them. A Health
Connect entry is identified by its record id: a re-sent record replaces its figures, a record
whose start moved replaces its older copy, and a `Deletion` line removes it. The same logs are
FHIR Observations ([fhir.md](fhir.md#nutrition-logs)).

### Knowing when an upload is processed

Processing is asynchronous. `GET /v1/users/{id}/coverage` returns, for each provider and local day,
the number of records of the largest upload or pull (not a count of stored records),
`pending_jobs` (work not finished yet: ETL jobs, and provider pulls queued or running) and
`parked_jobs` (ETL work that exhausted its retries and needs an operator). After an
upload, or after a user connects a provider (the backfill), poll until `pending_jobs` is 0. A
pull that keeps failing stays pending while it retries: `GET /v1/users/{id}/freshness` gives
its `last_error`. A server that would rather not poll can subscribe to the `data.written`
[webhook](webhooks.md). Coverage is not paged: at most 10000 days, the earliest, with
`truncated: true` when more matched.

A finished job can still have dropped some lines: a value out of range, a missing `startDate`,
a unit that does not convert. `rejected_records` counts the user's lines in that state (all
providers and days, not narrowed by the filters), each line once even if the object was
processed again; an object that failed as a whole, with no line singled out, counts as one. A
line the server later recovers, after a fix, stops counting. A non-zero value after `pending_jobs` reaches 0 means some uploaded lines were
not stored; an operator finds each line and its reason in `ohs_data.failed_records`.

## Time tags

A time tag gives context to a user's data: an interval with a `kind` from a fixed vocabulary
(`illness`, `injury`, `travel`, `jet_lag`, `vaccination`, `medication`, `alcohol`, `other`), an
optional `label`, `note` and IANA `timezone`, and an `end_at` that stays null while the tag is
ongoing. `POST /v1/users/{id}/tags` records one, `PATCH` changes it (for example
`{"end_at":"2026-03-05"}` to close it), `DELETE` removes it. `GET /v1/users/{id}/tags` lists them
by `start_at`; `start` and `end` keep the tags that overlap the window, ongoing tags included, and
`kind` keeps one kind. The server computes nothing from them. Vocabulary, overlap rules and
examples: [time-tags.md](time-tags.md).

```sh
curl -s -X POST $OHS/v1/users/$USER_ID/tags -H "Authorization: Bearer $KEY" \
  -H 'Content-Type: application/json' -d '{"kind":"illness","label":"Flu","start_at":"2026-03-02"}'
curl -s "$OHS/v1/users/$USER_ID/tags?start=2026-03-01&end=2026-04-01" -H "Authorization: Bearer $KEY"
```

## App records

An app record is a JSON document your app keeps for a user (a journal page, a check-in), in a
collection your app names, kept in step between the user's devices. `POST
/v1/users/{id}/app-records/{collection}` writes 1 to 200 changes, each on top of the revision the
device last saw, and answers each one `applied`, `conflict` (with the current record) or `rejected`.
`GET` on the same path lists what changed `after` a revision, deleted records included. Both take a
token of the user. The server stores the documents and computes nothing from them. Conflicts,
cursors and limits: [app-records.md](app-records.md).

```sh
curl -s -X POST $OHS/v1/users/$USER_ID/app-records/journal -H "Authorization: Bearer $KEY" \
  -H 'Content-Type: application/json' \
  -d '{"changes":[{"id":"5b0c1f0e-2a53-4b1e-9b52-0d3e5a0c7b11","payload":{"note":"Slept well"}}]}'
curl -s "$OHS/v1/users/$USER_ID/app-records/journal?after=0" -H "Authorization: Bearer $KEY"
```

## Self reports

A self report is the person's own rating, a whole number on a fixed scale: `feeling`, `mood`,
`stress`, `energy`, `sleep_quality` and `muscle_soreness` from 1 to 5, `exertion` and `pain` from
0 to 10. `POST /v1/users/{id}/self-reports` records 1 to 100 of them (tenant key, or the user's
own token with scope `upload`) and answers 202; each becomes a quantity sample of type
`reported_<kind>` from the source `self_report`, read back with `/samples`, `/samples/stats`,
FHIR (category `survey`) and the exports. A report sent again with the same `id` replaces its
value. Scales, retries and corrections: [self-reports.md](self-reports.md).

```sh
curl -s -X POST $OHS/v1/users/$USER_ID/self-reports -H "Authorization: Bearer $KEY" \
  -H 'Content-Type: application/json' \
  -d '{"reports":[{"kind":"feeling","value":4,"start_at":"2026-03-01T07:30:00Z","timezone":"Europe/Paris"}]}'
curl -s "$OHS/v1/users/$USER_ID/samples?type=reported_feeling" -H "Authorization: Bearer $KEY"
```

## Lab results

`POST /v1/users/{id}/labs` (`data:write`; tenant key, or the user's own token with scope
`upload`) takes lab results as FHIR R4 (a Bundle, a DiagnosticReport or an Observation of
category laboratory) or as a simple JSON form, and answers 202. Each result is stored once per
`id`: an amended copy replaces it, the latest upload wins. `GET /v1/users/{id}/labs` lists
them (filters `code`, `analyte`, `report`, `start`, `end`), `GET /v1/users/{id}/labs/reports/{report_id}`
reads one report, and FHIR serves them as Observations of category `laboratory` and
DiagnosticReports. Mapping, unit normalization and amendments: [labs.md](labs.md).

```sh
curl -s -X POST $OHS/v1/users/$USER_ID/labs -H "Authorization: Bearer $KEY" \
  -H 'Content-Type: application/json' \
  -d '{"reports":[{"id":"r1","collected_at":"2026-03-04T07:30:00Z","results":[{"id":"r1-glu","loinc":"2345-7","value":5.4,"unit":"mmol/L"}]}]}'
curl -s "$OHS/v1/users/$USER_ID/labs?code=2345-7" -H "Authorization: Bearer $KEY"
curl -s "$OHS/v1/users/$USER_ID/labs?analyte=glucose" -H "Authorization: Bearer $KEY"
```

## Health records

The record a user's EHR holds, pulled by the [SMART on FHIR connector](connectors/smart-fhir.md), is
read as FHIR: `GET /v1/users/{id}/fhir/Condition`, `/AllergyIntolerance`, `/MedicationRequest`,
`/Immunization`, `/Procedure` and `/DiagnosticReport` (`data:read`), one resource with
`/{resource_id}`, or everything with `$everything`. Its lab results are in
`GET /v1/users/{id}/labs` and its vital signs in the samples, next to those of the user's devices.
What is served and what is left out: [fhir.md](fhir.md#health-records).

## Share links

`POST /v1/users/{id}/shares` makes a SMART Health Link: a snapshot of the user's records of some
categories (`heart`, `sleep`, `activity`...) in a time window, written as a FHIR R4 Bundle,
encrypted with a fresh key and stored as ciphertext only. The answer holds the link (`uri`,
`shlink:/...`) and the built-in viewer's link (`viewer_url`), once: the server keeps no key.
`expires_at` is required, a `passcode` optional. `GET /v1/users/{id}/shares` lists the user's
links (never a key or a link), `GET .../shares/{share_id}` adds who opened one, and `DELETE`
revokes it. The reader's viewer calls the public `POST /shl/{manifest_id}` with no credential.
Categories, the reader's side, revocation and limits: [share-links.md](share-links.md).

```sh
curl -s -X POST $OHS/v1/users/$USER_ID/shares -H "Authorization: Bearer $KEY" \
  -H 'Content-Type: application/json' \
  -d '{"categories":["heart","sleep"],"start":"2026-09-01","end":"2026-10-01","expires_at":"2026-10-21T00:00:00Z"}'
```

## FHIR R4

`GET /v1/users/{id}/fhir/Observation` serves the same quantity samples, blood pressure readings
(a systolic and a diastolic sample paired into one panel), sleep sessions, workouts, daily
summaries, ECG recordings and nutrition logs as FHIR R4 Observations, in one `searchset` Bundle (`application/fhir+json`) in time
order, paged by its `next` link, and `GET /v1/users/{id}/fhir/Observation/{observation_id}` reads
one back. Filters: `type`, `code` (`http://loinc.org|8867-4`), `category` (`vital-signs`,
`laboratory`, `activity`), `start`, `end`. The user is `GET /v1/users/{id}/fhir/Patient/{id}`,
the devices the records came from `/fhir/Device`, who produced an Observation
`/fhir/Provenance?target=Observation/{observation_id}`, and
`/fhir/Patient/{id}/$everything` pages through all of them in one Bundle. The mapping, the
profiles met and the limits are in [fhir.md](fhir.md).

```sh
curl -s "$OHS/v1/users/$USER_ID/fhir/Observation?type=heart_rate&start=2026-03-01&limit=50" \
  -H "Authorization: Bearer $KEY"
```

## Open mHealth

`GET /v1/users/{id}/omh/data-points` serves heart rate, steps, blood pressure, body
measurements, vital signs, blood glucose, active energy, sleep sessions and workouts as
[Open mHealth](https://www.openmhealth.org/) data points (a `header` and a `body` that follows one
schema of the catalog, checked against the official schemas in CI), in the order of the FHIR
search, paged like every list. Filters: `schema` (`omh:heart-rate`), `start`, `end`. The mapping
and its limits are in [open-mhealth.md](open-mhealth.md).

```sh
curl -s "$OHS/v1/users/$USER_ID/omh/data-points?schema=omh:blood-pressure&start=2026-03-01" \
  -H "Authorization: Bearer $KEY"
```

## Exports

`GET /v1/users/{id}/exports/{dataset}` streams every record of one list (`samples`,
`category-samples`, `sleep`, `workouts`, `nutrition`, `daily`, `ecg` or `labs`) in `[start, end)` as one CSV
(`format=csv`, the default) or Parquet (`format=parquet`) file, with the columns of the list's
JSON records. Not paged. See [exports.md](exports.md).

```sh
curl -sOJ "$OHS/v1/users/$USER_ID/exports/samples?format=parquet&start=2026-01-01" \
  -H "Authorization: Bearer $KEY"
```

`GET /v1/users/{id}/archive` streams everything the instance holds about one user as one zip
file, to answer a data portability request: the user and its connections (never a token),
every record of every list as NDJSON, a FHIR R4 `collection` Bundle, the Open mHealth data
points and every raw payload byte for byte, with a `manifest.json` that counts them. It takes a
tenant key, or a user token with scope `read` for its own user (another user is a 404). See
[exports.md](exports.md#complete-user-archive-data-portability).

```sh
curl -sOJ "$OHS/v1/users/$USER_ID/archive" -H "Authorization: Bearer $KEY"
```

## Webhooks

Rather than polling coverage, register an endpoint with `POST /v1/webhooks` and be told when a
sync writes or deletes records, a user is erased, a connection needs the user to sign in
again, a time tag changes or a share link is made, stopped or opened. Requests are signed per Standard Webhooks and retried for about 28 hours. Events,
signature verification and the routes: [webhooks.md](webhooks.md).

An endpoint also shows three read only fields that say why nothing arrives:
`consecutive_failures` (failed attempts since the last success), `paused_until` (set while the
endpoint is paused after failures in a row, null otherwise) and `previous_secret_expires_at`
(until when the secret the last rotation replaced also signs, null outside a rotation).
`POST /v1/webhooks/{webhook_id}/rotate-secret` answers with the new `secret` and that same
`previous_secret_expires_at`; send `{"expire_previous": true}` to end the old secret at once
after a leak (the answer then has `previous_secret_expires_at` null).

### Event stream

`GET /v1/events/stream` (`webhooks:read`) streams the same events as Server-Sent Events, for a
backend without a public receiver; `GET /v1/users/{id}/events/stream` (`data:read`, a tenant key
or that user's token with scope `read`) streams one user's. Filter with `types` and `user_id`,
resume with `Last-Event-ID` within 24 hours. See [events-stream.md](events-stream.md).

## Audit log

Every request authenticated with a tenant key or a user token, every key command of
`ohs admin` and every completed erasure is recorded in an append-only audit log: the credential,
the action, the user it concerns, the route pattern and the status, never a value read or
written. Read it with `GET /v1/audit` (tenant key; filters `user_id`, `action`, `actor_type`,
`actor_id`, `since`, `until`). Details: [audit-log.md](audit-log.md).

## Consent

Per user, per source and per data category: `PUT /v1/users/{id}/consents/{provider}` with
`{"granted":["heart","sleep"],"evidence":"..."}` sets the categories the user allows from that
source (the others are revoked), `DELETE` revokes them all, `GET /v1/users/{id}/consents` and
`GET /v1/users/{id}/consents/history` read the state and every change. Records outside the
grant are not stored, and a revoked category's stored records are deleted. Details:
[consent.md](consent.md).

## Running the instance

These routes back the [admin console](console.md); a script can call them too. All take a tenant
API key and are recorded in the audit log.

| Route | Purpose |
|---|---|
| `GET /v1/tenant` | The tenant of the key: `id`, `name`, `admin`, and the `id`, `prefix` and `scopes` of the key in use |
| `GET /v1/keys`, `POST /v1/keys` | The tenant's API keys (revoked ones included, `current` marks the one in use, `expires_at` its expiry or null, `scopes` what it may do); create one, optionally with `{"expires_at": "...", "scopes": [...]}` (see [key scopes](#key-scopes)), its full `key` is in the 201 answer only (`Cache-Control: no-store`) |
| `DELETE /v1/keys/{key_id}` | Revoke a key and the user tokens it minted; 409 for the key making the call |
| `DELETE /v1/users/{id}/tokens`, `DELETE /v1/users/{id}/tokens/{token_id}` | Revoke every token of a user (`{"revoked": n}`), or one by the `id` of its mint response (204) |
| `GET /v1/pipeline` | The tenant's pipeline in one answer: users, sources (connections per provider and status, rate limit pauses), sync runs, processing jobs, rejected records, raw data stored in the last 24 hours, webhook endpoints and deliveries |
| `GET /v1/pipeline/sync-runs` | Sync runs across the tenant's users, newest first; filters `status` and `provider`, paged with `cursor` and `limit` |
| `GET /v1/pipeline/etl-jobs` | Processing jobs; `status` is `parked` (default), `pending` or `running`; filter `provider`, paged with `cursor` and `limit` |
| `POST /v1/pipeline/etl-jobs/{job_id}/retry` | Queue a parked job again with fresh attempts; 409 when it is not parked |
| `POST /v1/pipeline/etl-jobs/retry` | Queue again every parked job of the tenant, or of one `provider` in the body; answers `{"retried": n}` |

Provider settings are instance wide, so their routes need a key of an
[instance admin](console.md#the-instance-admin) tenant (403 otherwise):

| Route | Purpose |
|---|---|
| `GET /v1/admin/providers` | Every connector of the binary: `status` (`active`, `off`, `not_configured`, `error`, `built_in`), where its keys come from (`env`, `console`), each key (required, secret, set, and its value only when it is not a secret), the redirect and notification URLs to register at the provider, and `sync`, the provider's [sync policy](background-sync.md#sync-policy-per-provider) in seconds (null for an upload from an app) |
| `GET /v1/admin/providers/{provider}` | One of them |
| `PATCH /v1/admin/providers/{provider}` | `{"keys": {"CLIENT_ID": "...", "CLIENT_SECRET": "..."}, "enabled": true}`; a `null` key removes it. The connector checks the keys before they are stored (422 with its message). 409 when the provider's keys come from the environment and the body changes keys |
| `DELETE /v1/admin/providers/{provider}` | Forget the keys and the on/off choice saved in the console; 404 when nothing was saved |

```sh
curl -s -X PATCH $OHS/v1/admin/providers/oura -H "Authorization: Bearer $KEY" \
  -H 'Content-Type: application/json' \
  -d '{"keys":{"CLIENT_ID":"...","CLIENT_SECRET":"..."},"enabled":true}'
```

<a id="admin-settings"></a>Server settings (see [console.md](console.md#settings-saved-from-the-console)), same keys:

| Route | Purpose |
|---|---|
| `GET /v1/admin/settings` | Every setting: name, label, section, type, default, `secret`, apply mode (`live`, `restart`, `bootstrap`), `source` (`env`, `console`, `default`), effective value (`set` for a secret), `invalid` when a stored value was skipped, and the `revision`. The answer carries `ETag: "<revision>"` |
| `PATCH /v1/admin/settings` | `{"OHS_X": "value", "OHS_Y": null}`; `null` removes the stored value. Needs `If-Match: "<revision>"`. All or nothing. 200 with the new `revision`, the `changed` names and `restart_required`; 428 without `If-Match`; 412 when the revision moved; 409 naming each setting that is bootstrap or set by the environment; 422 with one message per invalid value |
| `GET /v1/admin/settings/export` | The effective configuration as a `.env` file; a secret is `# set` |
| `GET /v1/admin/processes` | The running processes (seen in the last 2 minutes) with `behind` and `stale` |

```sh
REV=$(curl -si $OHS/v1/admin/settings -H "Authorization: Bearer $KEY" | awk -F'"' 'tolower($1) ~ /^etag/ {print $2}')
curl -s -X PATCH $OHS/v1/admin/settings -H "Authorization: Bearer $KEY" \
  -H 'Content-Type: application/json' -H "If-Match: \"$REV\"" \
  -d '{"OHS_LOG_LEVEL":"debug","OHS_OLD":null}'
```

An instance that serves several teams manages their tenants with the same admin keys, as
`ohs admin tenant` and `ohs admin key` do from a shell. Shapes, examples and the audit trail:
[admin-api.md](admin-api.md).

| Route | Purpose |
|---|---|
| `GET /v1/admin/tenants` | Every tenant (`id`, `name`, `admin`, `created_at`, `active_keys`), oldest first, paged with `cursor` and `limit` |
| `POST /v1/admin/tenants` | `{"name": "..."}`: a tenant (never an admin) and its first key, whose full `key` is in the 201 answer only (`Cache-Control: no-store`) |
| `GET /v1/admin/tenants/{tenant_id}` | One tenant |
| `GET /v1/admin/tenants/{tenant_id}/pipeline` | The tenant's `GET /v1/pipeline` answer |
| `GET`, `POST /v1/admin/tenants/{tenant_id}/keys` | The tenant's keys; create one, its full `key` in the 201 answer only |
| `DELETE /v1/admin/tenants/{tenant_id}/keys/{key_id}` | Revoke one of its keys; 409 for the key making the call |
| `POST /v1/admin/tenants/{tenant_id}/demo-user` | `{"external_ref": "demo-user", "days": 30}`, both optional: a user of the tenant filled with [synthetic data](demo.md), 201 when created, 200 when it existed |

## MCP

`POST /mcp` speaks the Model Context Protocol for AI agents, read only. See [mcp.md](mcp.md).

## Provider-facing and operational routes

| Route | Purpose |
|---|---|
| `GET /connect`, `GET /connect/{provider}`, `POST /connect/{provider}` | The [hosted connection page](connect-page.md), for the user's browser |
| `GET /oauth/{provider}/callback` | OAuth redirect target you register with the provider |
| `POST /shl/{manifest_id}`, `GET /shl/file/{ticket}` | A [share link](share-links.md)'s manifest and file, for the reader's viewer |
| `GET /shl/view` | The built-in share link viewer |
| `POST /inbound/{provider}` | Provider push notifications, verified with the provider's own scheme |
| `GET /inbound/{provider}` | Notification URL check and subscription challenge |
| `GET /healthz` | Liveness |
| `GET /readyz` | Readiness: database ping, schema version and raw store check. 503 when one fails, including a database whose schema is not at the version this build migrates to (a pending or half done migration, or a newer release's schema); the version check is kept for 10 seconds. The body then says "database schema is not at the version this binary needs", without versions: those are in the server log |
| `GET /metrics` | Prometheus text format; absent when `OHS_METRICS=false` |
| `GET /v1/setup`, `POST /v1/setup` | The browser [first-run setup](setup.md): creates the first tenant and its key with `OHS_SETUP_TOKEN`, once; only when that is set |
| `GET /console` | The [admin console](console.md) (HTML), only when `OHS_CONSOLE` is `true` or `read-only` |

The OAuth callback, the notification routes and the share link manifest and file routes take
no credential and are rate limited per client address (and the notification routes per provider): over a limit they answer 429 with a
problem body and `Retry-After` in seconds, before any work. Limits and the reverse proxy
setting are in [self-hosting.md](self-hosting.md#rate-limits).

`/metrics` is global to the instance (not per tenant). It asks for the `OHS_METRICS_TOKEN` bearer
token, refuses every scrape when no token is set, and can move to a private address with
`OHS_METRICS_LISTEN`; see [self-hosting.md](self-hosting.md#metrics).
