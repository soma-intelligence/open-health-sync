# Self-hosting Open Health Sync

This page covers Docker Compose. To run it on Kubernetes, use the Helm chart in
`deploy/helm/ohs`: see [Kubernetes with Helm](helm.md). The configuration, backup and operating
notes below apply to both; the commands are written for compose.

No server of your own? [Render, Fly.io and Railway](deploy-platforms.md) runs it on Render (one
button), Fly.io or Railway, with TimescaleDB and a persistent raw store.

## Quick start

Needs Docker Compose v2.24 or later, and `openssl`. Run every command from the repository
root. This is the README sequence:

```sh
cp .env.example .env
sed -i.bak "s|^OHS_ENCRYPTION_KEY=.*|OHS_ENCRYPTION_KEY=$(openssl rand -base64 32)|" .env
sed -i.bak "s|^POSTGRES_PASSWORD=.*|POSTGRES_PASSWORD=$(openssl rand -hex 24)|" .env
docker compose --env-file .env -f deploy/docker-compose.yml up -d --wait
docker compose --env-file .env -f deploy/docker-compose.yml run --rm ohs doctor
docker compose --env-file .env -f deploy/docker-compose.yml exec ohs /ohs admin tenant create --name dev
```

No wearable account yet? Fill the instance with 90 days of synthetic data from six sources, and
get a tenant key, a user and example calls to try ([demo.md](demo.md)):

```sh
docker compose --env-file .env -f deploy/docker-compose.yml exec ohs /ohs seed --demo
```

Compose reads `${...}` variables (`OHS_VERSION`, `OHS_HTTP_PORT`, `OHS_HTTP_BIND`, `POSTGRES_PASSWORD`, `S3_*`)
from the shell or `--env-file`, so keep `--env-file .env` on every `docker compose` command.
The containers read `.env` themselves either way.

`POSTGRES_PASSWORD` is required (0.4.0 and later): the compose file has no default, and every
`docker compose` command stops with "set POSTGRES_PASSWORD" when it is missing or empty. The
second `sed` line generates one, in hex because compose puts it into `OHS_DATABASE_URL` as it
is, without percent-encoding. If you choose your own, keep to hex or URL-safe characters
(letters, digits, `-`, `.`, `_`, `~`): an `@`, `/`, `?`, `#`, `&`, `:` or `%` breaks the URL or
changes what it means, and compose reads a `$` as the start of a variable. The
password is only applied when the database volume is first created. An install made before
0.4.0 without one runs on the old default: put `POSTGRES_PASSWORD=ohs` in `.env` to keep it
running, then change it as described under [rotating secrets](#rotating-secrets). The
connection inside the compose network uses `sslmode=disable`: the bundled Postgres has no
certificate, its port is not published, and the traffic stays on this host. A database on
another host needs TLS, see [hardening.md](hardening.md#network-and-tls).

`OHS_ENCRYPTION_KEY` must hold 32 random bytes in base64; the `sed` line above fills it. Keep
it: it encrypts the OAuth tokens stored in the database. To change it later, follow
[rotating the encryption key](key-rotation.md) (0.2.0 and later; on 0.1.0 a new key leaves the stored tokens unreadable). If it is empty, `ohs` exits at start
and its container restarts in a loop, never healthy. `ohs doctor` then prints a freshly
generated key: paste it into `.env` and run the same `up -d` command again, so the container is
recreated with the new environment.

The `ohs` container runs `ohs up`, which is `ohs migrate up` followed by
`ohs serve` (the runtime image has no shell, so the binary chains them). Its
healthcheck is `ohs doctor --quick` (database, schema version and raw store): the container is
healthy once the migrations are done, and `docker compose logs ohs` names the one that runs.

### Port, and a second install

The API is published on host port 8080 of `127.0.0.1`, so only this machine reaches it: other
machines go through a reverse proxy with TLS (see below), or set `OHS_HTTP_BIND=0.0.0.0` in
`.env` to publish plain http on every interface. Set `OHS_HTTP_PORT` in `.env` to use another port, and
set `OHS_PUBLIC_URL` to match: `ohs doctor` cannot tell when they disagree, and OAuth callbacks
use `OHS_PUBLIC_URL`.

```sh
OHS_HTTP_PORT=8081
OHS_PUBLIC_URL=http://localhost:8081
```

The compose project is named `ohs`, which also names its containers and volumes. A second
install on the same host must use another project name and another port, or it takes over the
first one's containers and data. Run it from its own checkout (the `ohs` container reads the
`.env` at the root of the checkout its compose file sits in), give that `.env` its own
`OHS_HTTP_PORT` and `OHS_PUBLIC_URL`, and pass the project name on every command:

```sh
docker compose -p ohs-test --env-file .env -f deploy/docker-compose.yml up -d --wait
```

`COMPOSE_PROJECT_NAME=ohs-test` in the shell does the same as `-p ohs-test`. Both installs can
run the same published tag. With the build overlay, both build the same `ohs:local` tag, so the
last build is what each runs after its next restart.

## ohs doctor

`ohs doctor` prints one `ok` or `fail` line per check and exits non-zero on any
failure: configuration, database, raw store, public URL, the required keys of
every enabled connector, and the keys that seal the stored secrets. For each enabled OAuth connector it prints the callback
URL to register with the provider: `<OHS_PUBLIC_URL>/oauth/<slug>/callback`.
A connector that needs keys and has none set gets a `skip` line,
`skip  connector withings: disabled (no keys)`; one with only some of its keys is a
`fail`. The stored OAuth tokens and webhook secrets are counted by the key that seals them: a
`warn` line (which does not fail the run) names how many still use a previous key or open with
no configured key, and says when `OHS_PREVIOUS_ENCRYPTION_KEYS` is no longer needed (see
[rotating the encryption key](key-rotation.md)). `transport` lines warn about a connection that leaves the
host in clear ([hardening](hardening.md)). `--quick` checks the database and raw store only. The full run also writes and deletes
a probe object in the raw store; a host folder bind mounted at `/var/lib/ohs/raw` must be
writable by the container user (`chown -R 65532:65532 <folder>`). `ohs serve` runs the same
write check at start and stops if it fails.

The doctor also reads the settings saved from the console. A `warn` line lists stored names no release setting reads
any more (`warn  settings: stored values no release setting reads any more: OHS_X (remove them with PATCH
/v1/admin/settings {"OHS_X": null})`), and one line per stored value a process would skip as invalid
(`warn  settings: stored value skipped: OHS_X: ...`). Neither fails the run. Before migration `0056` it prints
`skip  settings`.

## Images and architectures

Each release publishes `ghcr.io/soma-intelligence/open-health-sync` for `linux/amd64` and
`linux/arm64`, tagged with the version (`0.6.0`) and `edge` (the newest final release, never a pre-release such as `0.6.0-rc.1`).
There is no `latest` tag while the version is 0.x: pin a version. The compose file
uses `${OHS_VERSION:-0.6.0}`; set `OHS_VERSION` to move to another release.
Release binaries for Linux and macOS (amd64, arm64) and their `checksums.txt` are
attached to each [GitHub release](https://github.com/soma-intelligence/open-health-sync/releases).
Releases after 0.1.0 sign the image digest and `checksums.txt` with Sigstore cosign (keyless);
[hardening.md](hardening.md#updates-and-image-signatures) has the verification commands.

The image is distroless (static, nonroot). Go cross-compiles, so no emulation is
involved: `make image` runs `docker buildx build --platform linux/amd64,linux/arm64`.
Postgres is pinned by its multi-arch index digest, so the same compose file works
on a Raspberry Pi.

### Build from source

The overlay `deploy/docker-compose.build.yml` builds the image from your checkout
(tagged `ohs:local`) instead of pulling it. It needs the `docker buildx` plugin
(`docker buildx version` answers).

```sh
docker compose --env-file .env -f deploy/docker-compose.yml -f deploy/docker-compose.build.yml up -d --build
```

Without buildx, compose falls back to the classic builder and fails with
`failed to parse platform : "" is an invalid OS component of ""`: the Dockerfile cross-compiles
with `FROM --platform=$BUILDPLATFORM`, which only BuildKit understands. Install buildx, or build
the image with the script the end to end suites use (it needs Go 1.26: it cross-compiles the
binary on the host with the Dockerfile's flags, then builds the Dockerfile's final stage around
it), and start without `--build`:

```sh
scripts/image-without-buildx.sh ohs:local
docker compose --env-file .env -f deploy/docker-compose.yml -f deploy/docker-compose.build.yml up -d
```

Add it before any other overlay (Raspberry Pi, S3). The end to end suites
(`make e2e`, `make reliability`) always build from source this way.

## Raspberry Pi 5 (4 GB)

```sh
docker compose --env-file .env -f deploy/docker-compose.yml -f deploy/docker-compose.pi.yml up -d
```

The overlay trims Postgres (`shared_buffers=128MB`, `effective_cache_size=512MB`,
`work_mem=4MB`, `max_connections=30`, `timescaledb.max_background_workers=4`) and
caps `ohs` at 512 MB with `GOMEMLIMIT=256MiB` and 2 uploads at once
(`OHS_INGEST_CONCURRENCY=2`, both open to its one tenant). See [Memory](#memory) for other
small hosts.

## S3 compatible raw store

```sh
docker compose --env-file .env -f deploy/docker-compose.yml -f deploy/docker-compose.s3.yml up -d
```

The overlay runs VersityGW (`versity/versitygw:v1.8.0`, pinned by digest, POSIX
backend) and creates the `ohs-raw` bucket. It was chosen by pulling the
candidates anonymously (VersityGW, SeaweedFS, RustFS) and keeping the first one
that passed the `rawstore` conformance suite. Never start it with `--nometa`:
conditional writes (`If-None-Match`) depend on the stored metadata. Set
`S3_ACCESS_KEY` and `S3_SECRET_KEY` in the environment to change the demo
credentials. To use AWS S3 or another service instead, skip the overlay and set
`OHS_RAW_STORE=s3://bucket?region=...` plus the usual `AWS_*` credentials.

To have every object encrypted by the service as it is written, whatever the bucket's default,
add `sse` to the URL (0.4.0 and later). It is off by default, because not every S3 compatible
server accepts the header:

| URL parameter | Effect on every write |
|---|---|
| `sse=AES256` | `x-amz-server-side-encryption: AES256` (keys managed by S3) |
| `sse=aws:kms` | `x-amz-server-side-encryption: aws:kms`, with the account's default KMS key |
| `sse=aws:kms&sse_kms_key_id=<key id or ARN>` | the same, with that KMS key; the credentials need `kms:GenerateDataKey` and `kms:Decrypt` on it |

```
OHS_RAW_STORE=s3://my-ohs-raw?region=eu-west-3&sse=aws:kms&sse_kms_key_id=alias/ohs-raw
```

Any other value stops `ohs` at start. Objects written before the setting keep the encryption
they had.

## Configuration

Environment variables, documented line by line in `.env.example`. Most settings can also be saved from the
[console](console.md#settings-saved-from-the-console), and for each setting a process runs with the first of: its
environment variable (or `_FILE` twin), the value saved in the console, the default. The environment wins.

A setting applies in one of three ways. **Live** settings reach every process within 30 seconds, without a restart:
`OHS_LOG_LEVEL`, `OHS_RETENTION_DAYS`, `OHS_AUDIT_RETENTION_DAYS`, `OHS_TRACKING_RETENTION_DAYS`,
`OHS_CONSENT_REQUIRED`, `OHS_BACKFILL_DAYS`, `OHS_WEBHOOK_PAUSE_AFTER`, `OHS_WEBHOOK_ROTATION_GRACE_HOURS`,
`OHS_RATE_LIMIT_API`, `OHS_RATE_LIMIT_AUTH_FAILURES`, `OHS_RATE_LIMIT_INBOUND`,
`OHS_RATE_LIMIT_INBOUND_PROVIDER` and `OHS_RATE_LIMIT_OAUTH`. **Restart** settings (all the others) are stored at once
and apply when each process next starts. **Bootstrap** settings are only read from the environment, never stored:
`OHS_DATABASE_URL`, `OHS_ENCRYPTION_KEY`, `OHS_ENCRYPTION_KEY_FILE`, `OHS_PREVIOUS_ENCRYPTION_KEYS`, every
`OHS_VAULT_*` variable, `OHS_RAW_STORE`, `OHS_LISTEN`, `OHS_OPS_LISTEN`, `OHS_METRICS_LISTEN`, `OHS_ROLES`,
`OHS_CONSOLE`, `OHS_SETUP_TOKEN`, `OHS_SETUP_TOKEN_FILE` and `OHS_BOOTSTRAP_TENANT`.

| Variable | Default | Meaning |
|---|---|---|
| `OHS_DATABASE_URL` | set by compose | Postgres connection URL; size its pool with `pool_max_conns` (see below) |
| `OHS_ENCRYPTION_KEY` | none, required | 32 random bytes, base64. Seals stored OAuth tokens and webhook secrets. `openssl rand -base64 32` makes one, or `ohs doctor` prints one |
| `OHS_ENCRYPTION_KEY_FILE` | none | Path of a file holding the key, used instead of `OHS_ENCRYPTION_KEY` (setting both is an error). If the file does not exist, `ohs` writes a random key into it on first start (mode 0600, parent folder created) and reads it back on every start after. For app store templates and Docker secrets. Back the file up with the database. 0.2.0 and later |
| `OHS_PREVIOUS_ENCRYPTION_KEYS` | none | Comma separated keys `OHS_ENCRYPTION_KEY` replaced: they still open what they sealed, never seal. Set only while [rotating the key](key-rotation.md). 0.2.0 and later |
| `OHS_VAULT_KEY_PROVIDER` | `local` | Which key guards the keys of the [health data vault](security-model.md#health-data-vault): `local`, `hashicorp`, `azurekv` or `awskms`. The last two need a binary built with their provider: the release binaries and image are (`-tags azurekv,awskms`); `make build` is not |
| `OHS_VAULT_ROOT_KEY` | derived | `local` provider: 32 random bytes, base64. Unset, the root key is derived from `OHS_ENCRYPTION_KEY` (HKDF-SHA-256), so an upgrade needs no new secret, and `ohs doctor` warns that one secret then guards both |
| `OHS_VAULT_ROOT_KEY_FILE` | none | Path of a file holding the root key, used instead of `OHS_VAULT_ROOT_KEY` (not both). It is never created: a missing file is an error |
| `OHS_VAULT_ROOT_KEY_PREVIOUS` | none | Comma separated root keys that were replaced: they still open, never wrap. Set only while rotating the root key |
| `OHS_VAULT_HASHICORP_ADDR` | none | HashiCorp Vault address, for example `https://vault.example.org:8200`. Required with `hashicorp` |
| `OHS_VAULT_HASHICORP_MOUNT` | `transit` | Mount of the transit engine |
| `OHS_VAULT_HASHICORP_KEY` | none | Name of the transit key, created with `derived=true` (`ohs` refuses it otherwise). Required with `hashicorp` |
| `OHS_VAULT_HASHICORP_TOKEN_FILE` | none | Path of a file holding the Vault token, read at each call so a renewed token is picked up. Unset, the token is `VAULT_TOKEN`. The file wins when both are set |
| `OHS_VAULT_AZURE_KEY_ID` | none | Azure Key Vault or Managed HSM key URI. Required with `azurekv` |
| `OHS_VAULT_AWS_KEY_ARN` | none | AWS KMS key ARN. Required with `awskms` |
| `OHS_VAULT_CACHE_USERS` | `1024` | Users whose unwrapped keys are kept in memory |
| `OHS_VAULT_CACHE_TTL` | `10m` | How long an unwrapped key stays in memory |
| `OHS_VAULT_AUTO_SEAL` | `true` | The `etl` role seals in the background what a version before 0.4.0 stored in clear, then stops looking. `false` leaves it to `ohs vault seal` |
| `OHS_PUBLIC_URL` | `http://localhost:8080` | Public base URL, used for OAuth callbacks, notification URLs and [share links](share-links.md). Use your https address |
| `OHS_RAW_STORE` | `file:///var/lib/ohs/raw` | `file:///path` or `s3://bucket?endpoint=&region=&path_style=true&sse=` |
| `OHS_ROLES` | `api,collect,etl` | Roles this process runs |
| `OHS_BOOTSTRAP_TENANT` | none | Creates this tenant at first start and logs its API key once. It is an [instance admin](console.md#the-instance-admin) |
| `OHS_LISTEN` | `:8080` | Listen address |
| `OHS_LOG_LEVEL` | `info` | `debug`, `info`, `warn` or `error`; logs are JSON on stderr |
| `OHS_CONSOLE` | `false` | `true` serves the [admin console](console.md) on `/console`, where you run the pipeline and turn providers on; `read-only` serves it without any action. It asks for a tenant API key and calls the API with it; off, the route is not mounted (404). The actions and `read-only` are 0.2.0 and later: 0.1.0 serves the read-only console |
| `OHS_SETUP_TOKEN` | none | 16 characters or more (`openssl rand -hex 32`). Turns on the browser [first-run setup](setup.md): with `OHS_CONSOLE` on, `/console/setup` creates the first tenant and shows its API key once, for whoever types this token, while the instance has no tenant. Unset, `/v1/setup` is not mounted. 0.2.0 and later |
| `OHS_SETUP_TOKEN_FILE` | none | Path of a file holding the setup token, used instead of `OHS_SETUP_TOKEN` (not both). Created with a random token (64 hex characters, mode 0600) when it does not exist. 0.2.0 and later |
| `OHS_TWIN` | `false` | `true` serves the [digital twin](twin.md): forecasts of a user's own figures on `/v1/users/{id}/twin` and as MCP tools. Computed on request, never stored; off, the routes answer 404. 0.5.0 and later |
| `OHS_METRICS` | `true` | Serve Prometheus metrics on `/metrics` (see [Metrics](self-hosting.md#metrics)) |
| `OHS_METRICS_TOKEN` | none | Bearer token a scrape of `/metrics` presents, 16 characters or more (`openssl rand -hex 32`). Without it the API listener refuses every scrape |
| `OHS_METRICS_LISTEN` | none | Serve `/metrics` on this address instead of the API listener, for example `127.0.0.1:9464`; the token is then asked for only when set |
| `OHS_OPS_LISTEN` | `127.0.0.1:8081` without the `api` role, none with it | Serve `/healthz`, `/readyz` and `/metrics` on this address, without a credential: the health checks and [worker metrics](observability.md#worker-metrics) of a process that serves no API. `/healthz` answers 503 when a [background loop is hung](observability.md#health). `off` turns it off. In a container set `:8081` and do not publish the port |
| `OHS_HOSTED_METRICS` | `false` | For an instance run as a hosted service. `true` counts the answers of `GET /v1/users/{id}/samples` per project and UTC day (by response class, and empty or not), and keeps the time of each project's first complete read of the day and of its first live sync, in this database: see [hosted metrics](observability.md#hosted-metrics). Nothing is sent anywhere. Give it to the `etl` processes first, then to every `api` process |
| `OHS_CONSENT_REQUIRED` | `false` | Store nothing from a source until the user's [consent](consent.md) for it is recorded; by default a source without consent stores everything |
| `OHS_AUDIT_RETENTION_DAYS` | `365` | Delete [audit events](audit-log.md) older than this many days, once a day; 0 keeps every event |
| `OHS_RETENTION_DAYS` | `0` | Delete raw files and normalized data older than this many days (the HealthKit record aliases of those rows included; deletion tombstones, tags and app records are kept). The chart of an EHR goes by when a pull last saw a resource, a week later; 0 keeps everything. After it is raised, a background pass can write the two or three days at the old cut again from the samples that remain. Next to the cutoff, one day per provider can keep a figure that also counts on the day it moved to (figures sent with a date and no time zone), until the retention removes it |
| `OHS_PULLS_PER_PROVIDER` | `4` | Pulls of one provider running at once, across every `collect` instance. See [provider rate limits](background-sync.md#provider-rate-limits) |
| `OHS_BACKFILLS_PER_PROVIDER` | `2` | Of those, backfills of new connections |
| `OHS_PULL_CONCURRENCY` | `4` | Pulls one `collect` process runs at once, all providers together (1 to 256). Each holds a database connection while it writes: see [pool size](#database-pool-size). 0.4.0 and later |
| `OHS_SCHEDULE_BATCH` | `1000` | Pulls one scheduling pass queues, once a minute (1 to 100000); the rest wait for the next pass. See [scheduling at scale](background-sync.md#scheduling-at-scale). 0.4.0 and later |
| `OHS_BACKFILL_DAYS` | none | How far back a new connection is pulled, in days, for every provider (1 to 1825, five years). Unset, each provider keeps its own window, 30 days for most; a provider that declares less keeps its own value. See [backfill](background-sync.md#backfill). 0.4.0 and later |
| `OHS_ETL_CONCURRENCY` | `4` | Processing jobs each tier of one `etl` process runs at once (1 to 64). There are two tiers, so the default is 8 jobs: size the [pool](#database-pool-size) with it. 0.4.0 and later |
| `OHS_ETL_JOBS_PER_USER` | `1` | Of the running jobs of one tier, how many may belong to one user, across every `etl` process (0 to 64, `0` for no cap). The writes of one user take turns anyway, so more than one mostly holds slots the other users wait for. 0.4.0 and later |
| `OHS_TRACKING_RETENTION_DAYS` | `90` | Delete sync log rows and finished processing jobs older than this many days, once a day. `0` means the default (90), 1 to 13 count as 14 and a negative value such as `-1` keeps them for ever. It never touches health data. 0.4.0 and later |
| `OHS_INGEST_CONCURRENCY` | `8` | Device uploads one `api` process handles at once; more answer 503 with `Retry-After`. The Pi overlay sets 2 |
| `OHS_INGEST_TENANT_CONCURRENCY` | half of `OHS_INGEST_CONCURRENCY`, rounded up | Of those, the share one tenant is sure to get. Past it a tenant still takes free slots, but leaves a reserve of one slot in eight (at least one) to the other tenants, so one tenant (a large import, a gzip bomb) cannot refuse their uploads: a lone tenant uses 7 of the 8 default slots. From 1 to `OHS_INGEST_CONCURRENCY`; equal to it, there is no share and no reserve (a single-tenant instance that wants every slot) |
| `OHS_INGEST_MAX_DECOMPRESSED_MIB` | `64` | How far one uploaded part may expand once decompressed, in MiB (1 to 512); a larger part answers 413. The SDKs and `ohs import` write parts of at most 8 MiB of NDJSON. 0.2.0 and earlier allowed 512 |
| `OHS_MAX_CONNECTIONS` | `4096` | HTTP connections the `api` process holds open at once (about 35 KB each); one over it is closed as soon as it is accepted, and the client retries |
| `OHS_WEBHOOK_ALLOW_PRIVATE` | `false` | `true` lets [webhook](webhooks.md) endpoints use plain http and private, loopback or link-local addresses (a receiver on the same host or network). Leave it off when tenants are not trusted |
| `OHS_WEBHOOK_CONCURRENCY` | `8` | [Webhook](webhooks.md) deliveries one `etl` process posts at once (1 to 256). 0.4.0 and later |
| `OHS_WEBHOOK_PER_ENDPOINT` | `2` | Of those, deliveries in flight to one endpoint, counted over every `etl` process (1 to `OHS_WEBHOOK_CONCURRENCY`). Give every `etl` process the same value. 0.4.0 and later |
| `OHS_WEBHOOK_PER_TENANT` | half of `OHS_WEBHOOK_CONCURRENCY` | Deliveries in flight to all the endpoints of one tenant, counted over every `etl` process (1 to `OHS_WEBHOOK_CONCURRENCY`; `4` with the default concurrency, at least 1), so one tenant with many slow endpoints leaves slots to the others. An instance with a single tenant can set it to `OHS_WEBHOOK_CONCURRENCY`. Give every `etl` process the same value. 0.4.0 and later |
| `OHS_WEBHOOK_PAUSE_AFTER` | `5` | Failed attempts in a row after which an endpoint is paused, then probed (0 to 1000, `0` never pauses). 0.4.0 and later |
| `OHS_STREAM_MAX` | `1000` | [Event streams](events-stream.md) one `api` process holds open at once (0 to 100000); one more answers 429. `0` turns the event stream off: its routes answer 404 and no event is kept for it. Give every process the same value. 0.4.0 and later |
| `OHS_STREAM_MAX_PER_TENANT` | `10` | Of those, the streams of one tenant (1 to `OHS_STREAM_MAX`); one more answers 429. Counted per `api` process. 0.4.0 and later |
| `OHS_WEBHOOK_ROTATION_GRACE_HOURS` | `24` | Hours the secret a rotation replaced keeps signing next to the new one (0 to 168); `0` ends it at once on every rotation. Read by the `api` role. 0.4.0 and later |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | none | Turns on OpenTelemetry traces, sent over OTLP to this address. The other standard `OTEL_` variables apply; see [observability](observability.md) |
| `OHS_RATE_LIMIT_INBOUND` | `30/120` | Notification requests (`/inbound/{provider}`) per client address: `rate/burst` in requests per second, `0` disables. See [rate limits](#rate-limits). 0.2.0 and later |
| `OHS_RATE_LIMIT_INBOUND_PROVIDER` | `300/600` | Notification requests per provider, whatever the address; `0` disables. 0.2.0 and later |
| `OHS_RATE_LIMIT_OAUTH` | `2/20` | OAuth callback requests per client address, and in buckets of their own `POST /v1/setup` requests and share link manifest and file requests; `0` disables. 0.2.0 and later |
| `OHS_RATE_LIMIT_API` | `200/2000` | Requests of one credential on the authenticated API (an API key by itself, the tokens of one user together), per `api` process; `0` disables. See [rate limits](#rate-limits). 0.4.0 and later |
| `OHS_RATE_LIMIT_AUTH_FAILURES` | `1/60` | Refused keys and tokens (401) per client address: past it, the refused ones of that address answer 429 instead of 401; a request with a valid key or token is never refused by it. `0` turns the throttle off (refused credentials are still recorded as `auth.failed`). Behind a reverse proxy it needs `OHS_TRUSTED_PROXIES`. 0.4.0 and later |
| `OHS_COMPRESSION` | `true` | Gzip JSON, NDJSON, FHIR, CSV and YAML responses of 1 KiB and more for a client that sends `Accept-Encoding: gzip`. Set `false` behind a reverse proxy that compresses. 0.4.0 and later |
| `OHS_TRUSTED_PROXIES` | none | Comma-separated CIDRs (or addresses) of your reverse proxies. Only a request from one of them has its client address read from `X-Forwarded-For`. 0.2.0 and later |
| `OHS_<PROVIDER>_CLIENT_ID`, `_CLIENT_SECRET` | none | Keys of a provider; its connector is on when they are set. Every process that runs `collect` or `etl` needs them (see below). Or save them from the [console](console.md#where-provider-keys-come-from) instead (0.2.0 and later); set here, they win |

### Memory

An upload in flight holds its whole body (at most 64 MiB of gzip) while it is checked and
stored, and the check decompresses it in a stream (at most 64 MiB, `OHS_INGEST_MAX_DECOMPRESSED_MIB`).
The rest of the process (the ETL workers, the pulls, the pools) stays around 100 to 300 MB.
An ETL job does not hold its part: a part with more than 10,000 samples is read twice and
written in chunks of 10,000 inside its one transaction, so a job peaks near 40 MiB of heap
whatever the size of the part (a 64 MiB part took over 500 MiB when it was held whole). Under the low memory profile (a soft
limit of 512 MiB or less) the chunks are 2,500 samples and a job peaks near 12 MiB. What a job
still holds whole are the records that need each other: sleep sessions with their stages,
workouts with their routes, ECG recordings, nutrition logs, provider daily summaries and
deletions.
Plan for about 200 MB plus 100 MB per upload slot in the worst case, when every slot holds a
large part at once; real parts from the SDKs and `ohs import` are 8 MiB of NDJSON or less.

| Profile | `mem_limit` | `GOMEMLIMIT` | `OHS_INGEST_CONCURRENCY` | Where |
|---|---|---|---|---|
| Default | `1g` | derived: `768MiB` | `8` | `deploy/docker-compose.yml`, the Helm chart (`resources.limits.memory: 1Gi`) |
| Low memory (Raspberry Pi 5 4 GB, a 1 GB VPS) | `512m` | `256MiB`, set by the overlay | `2` | `deploy/docker-compose.pi.yml` |
| Large (several tenants importing at once) | `2g` | derived: `1536MiB` | `16` | set `OHS_MEM_LIMIT=2g` and `OHS_INGEST_CONCURRENCY=16` |

Keep the two together: about 200 MB plus 100 MB per slot of `OHS_INGEST_CONCURRENCY` in
`mem_limit`. Raising the slots without the limit lets a burst of large uploads reach it.

- **`mem_limit`** (compose; `OHS_MEM_LIMIT` in `deploy/.env` or the shell changes it) is the
  container's hard limit: above it the kernel restarts `ohs` alone (the restart policy brings it
  back in a second, and an upload cut short is retried by its client), instead of the host's
  out-of-memory killer picking a process, Postgres included.
- **`GOMEMLIMIT`** is the Go runtime's soft limit: it collects garbage harder as the heap gets
  near it. When it is unset or empty, `ohs` sets it itself to three quarters of the container's
  memory limit (cgroup v1 or v2) and logs `memory limit set from the container's`, so it follows
  `OHS_MEM_LIMIT`. The compose file leaves it empty; `OHS_GOMEMLIMIT` overrides it (keep it
  under `mem_limit`). Without a container limit (a plain VM, `ohs` run by systemd without
  `MemoryMax`) nothing is derived, so set `GOMEMLIMIT` there.
- **Fewer slots, less memory.** Lowering `OHS_INGEST_CONCURRENCY` is what bounds the peak: a
  client over the limit gets 503 with `Retry-After` and retries (the SDKs and `ohs import` do).

### Database pool size

Each process opens one Postgres pool. The compose file sets `pool_max_conns=20` (all roles in
one process). Set it in the URL form of `OHS_DATABASE_URL` (`postgres://...?pool_max_conns=20`):
the keyword/value form (`host=db pool_max_conns=20`) is not supported for it, because the
migrations and `ohs doctor` drop the `pool_` parameters from the URL form only. Without a
setting, the pool holds up to 20 connections (0.4.0 and later; before, pgx sized it to the
number of CPUs, at least 4, which was too small once several roles shared it: the ETL alone
runs 4 jobs per tier on two tiers, and the uploads, pulls, deletion worker and background jobs
each hold a connection while they work). The pool only opens the connections it uses. Set
another size with `pool_max_conns` in the URL:

```
OHS_DATABASE_URL=postgres://ohs:secret@db:5432/ohs?sslmode=disable&pool_max_conns=20
```

| Roles in the process | Recommended `pool_max_conns` |
|---|---|
| `api,collect,etl` (the default, and the Pi) | 20 |
| `api` only | 12 |
| `collect` only | 8 |
| `etl` only | 12 |

The table fits the defaults. A process holds a connection per job at work: add what you add to
`OHS_ETL_CONCURRENCY` twice (it counts per tier, and there are two), and once what you add to
`OHS_PULL_CONCURRENCY` and `OHS_WEBHOOK_CONCURRENCY`. A pool that is too small does not fail:
jobs wait for a connection, and the extra concurrency buys nothing.

Keep the sum over all processes under Postgres `max_connections` (100 by default, 30 in the Pi
overlay), with a few to spare for `psql` and migrations. With the default of 20, that is four
processes on a stock Postgres: with more (split roles and several replicas), set a smaller
`pool_max_conns` per role from the table, or raise `max_connections`.

### Provider keys in every role

The `collect` role pulls and subscribes; the `etl` role carries out user deletions, which revoke
grants and unsubscribe notifications at the provider. Give the provider keys to every process
that runs either role. A process without them cannot call that provider: it logs a warning, and
a deletion it carries out still deletes the data but leaves the grant valid at the provider.

Keys saved from the [console](console.md) need none of this: they are stored in the database,
sealed with `OHS_ENCRYPTION_KEY`, and every process reads them within 30 seconds. Each process
still needs the same `OHS_ENCRYPTION_KEY`.

Put a reverse proxy with TLS in front of port 8080; the bearer secrets travel in headers.
[hardening.md](hardening.md) is the full production checklist, and
[security-model.md](security-model.md) the threat model behind it.

### Reverse proxy

[`deploy/Caddyfile`](../deploy/Caddyfile) is a working Caddy configuration with automatic TLS:
every path of the host goes to `ohs`. When the same host serves other pages too (a sign-in
portal, a landing page), name the routes of `ohs` first and send only the rest elsewhere, as its
second, commented example does: `/healthz`, `/readyz`, `/openapi.yaml`, `/metrics`, `/v1/*`,
`/mcp`, `/oauth/*`, `/inbound/*`, `/connect`, `/connect/*`, `/shl/*` and `/console`. A
catch-all redirect placed before them answers `/healthz` and `/readyz` with a 302, which an
uptime monitor or a load balancer reads as down (and breaks the provider callbacks the same way).
Check from outside with `curl -i https://health.example.org/healthz`: the answer is `200` and
`ok`, with no `Location` header.

The file also adds the usual security headers to every response: `Strict-Transport-Security`
(one year; without `includeSubDomains`, which you add only when every subdomain serves https),
and, where `ohs` did not already send its own, `X-Content-Type-Options: nosniff`,
`X-Frame-Options: DENY`, `Referrer-Policy: no-referrer` and a `Permissions-Policy` that turns
off camera, microphone, geolocation and payment. With another proxy, set the same headers there.

### Rate limits

The provider-facing routes take no credential: `POST` and `GET /inbound/{provider}`
(notifications and the URL check) and `GET /oauth/{provider}/callback`. Neither does
`POST /v1/setup` (the [first-run setup](setup.md)), which checks a token, nor the
[share link](share-links.md) routes `POST /shl/{manifest_id}` and `GET /shl/file/{ticket}`. Each notification may
verify a signature, write rows and queue pulls, and each callback reads the database, so an
in-memory token bucket bounds them, per `api` process. A request over a limit is answered 429
with `Retry-After` (seconds) before any work, and counted in `/metrics` as
`ohs_rate_limited_total{route_group="inbound"}`, `{route_group="oauth_callback"}`,
`{route_group="setup"}` or `{route_group="share"}`.

Since 0.4.0 the authenticated API is limited too, per credential rather than per address
(`{route_group="api"}`), and a client address that presents refused keys or tokens in a row
gets 429 instead of 401 for the next ones it presents (`{route_group="auth_failure"}`); see
[api.md](api.md#rate-limit) for what a client sees. That throttle only answers requests whose
credential was refused: a valid key or token is looked up and served whatever its address
presented before, so one client guessing cannot lock out the others behind the same address.
Each refused credential also counts in `ohs_auth_failures_total`.

| Bucket | Default | Variable |
|---|---|---|
| Notifications, per client address | 30 requests/s, bursts of 120 | `OHS_RATE_LIMIT_INBOUND` |
| Notifications, per provider (all addresses) | 300 requests/s, bursts of 600 | `OHS_RATE_LIMIT_INBOUND_PROVIDER` |
| OAuth callbacks, per client address | 2 requests/s, bursts of 20 | `OHS_RATE_LIMIT_OAUTH` |
| First-run setup (`POST /v1/setup`), per client address | same as OAuth callbacks, its own bucket | `OHS_RATE_LIMIT_OAUTH` |
| Share link manifest and file requests, per client address | same as OAuth callbacks, their own bucket | `OHS_RATE_LIMIT_OAUTH` |
| Authenticated requests, per credential (an API key; the tokens of one user together) | 200 requests/s, bursts of 2,000 | `OHS_RATE_LIMIT_API` |
| Refused keys and tokens (401), per client address | 60 in a row, then 1 a second | `OHS_RATE_LIMIT_AUTH_FAILURES` |

The values are `rate/burst` (`30/120`; the rate may be a decimal, `0.5/10`), and `0` turns a
bucket off. The defaults sit well above what a provider sends, batched notifications and a
large backfill included; providers retry a 429. The per provider bucket keeps a flood from
many spoofed addresses from queueing unlimited work. An IPv6 client is counted by its /64.
Buckets idle for 10 minutes are dropped, and at most 100,000 addresses are tracked per route
group: beyond that, new addresses share one bucket until idle ones are dropped, except for
refused credentials, where an address past the cap is counted and never throttled.

The limits per client address need `OHS_TRUSTED_PROXIES` behind a reverse proxy. Without it
every client has the proxy's address: the 60 refused credentials are shared by all of them, a
guesser is slowed down no more than anyone, and a client presenting a revoked or expired key
gets 429 where it would get 401. `ohs serve` logs a warning at start when it listens on
anything but a loopback address and `OHS_TRUSTED_PROXIES` is empty.

The client address is the TCP peer. Behind a reverse proxy every request comes from the proxy,
so list the proxy in `OHS_TRUSTED_PROXIES`: for a request from one of those addresses, the
client is the rightmost `X-Forwarded-For` entry that is not itself a trusted proxy. The header
is ignored from any other peer, so a client cannot pick its own address. With the bundled
compose file and a proxy on the host in front of the published port 8080, requests reach the
container from the Docker bridge gateway. Make sure the proxy appends the address it received
the request from to `X-Forwarded-For` (most do by default), then trust the bridge networks:

```
# .env
OHS_TRUSTED_PROXIES=172.16.0.0/12
```

Name only addresses your proxies use: a trusted range that also holds clients lets them forge
the header. Several `api` processes each keep their own buckets, so the limits add up across
them.

## Upgrading

Releases are 0.x: any of them may change the API, the configuration or the schema, so read the
[changelog](../CHANGELOG.md) and the release notes first, and take a backup
([`scripts/backup.sh`](backup-and-restore.md)). Then pin
the new version in `.env` and recreate the container:

```sh
# .env: OHS_VERSION=0.6.0
docker compose --env-file .env -f deploy/docker-compose.yml pull ohs
docker compose --env-file .env -f deploy/docker-compose.yml up -d --wait
docker compose --env-file .env -f deploy/docker-compose.yml exec ohs /ohs version
```

The container runs `ohs up`, so pending migrations apply on start; `ohs migrate version` prints
the schema version. From 0.4.0 new health data is sealed by the
[vault](security-model.md#health-data-vault), and what an earlier version stored is sealed in the
background once the new version runs: a minute after the start, one process at a time, at half
speed so the server stays responsive. `ohs vault seal` does it at full speed (it works in batches
and resumes after a stop), and `ohs vault status --check` exits non-zero while anything is still
stored in clear. **Back up `OHS_ENCRYPTION_KEY` (or the vault root key, when it has its own) apart
from the database before the upgrade**: once sealed, the data does not open without it. To choose
the moment yourself, set `OHS_VAULT_AUTO_SEAL=false` first. Once a
row is sealed, 0.3.0 and earlier cannot read it. There is no step-by-step downgrade (`ohs migrate down --all` drops
everything): to go back, run the old version on a restored backup.

Without compose, the order is the same: back up, stop `ohs`, replace the binary, then start it
with `ohs up` (or run `ohs migrate up` before `ohs serve`). Several processes on one database
(split roles) must all run the same version: stop them all, migrate once, then start the new
version everywhere.

A release can also correct a rule that applies to what is already stored. The `etl` role then goes over
the stored records in the background, one user at a time, from a minute after the start. It needs no
command, works half of the time at most and goes on where it was after a restart. The
[demo data](demo.md) (34,000 samples) took 0.1 seconds to correct what is worn; a user with 210,000 Health
Connect samples, all to correct, took 7 seconds of work, so about 15 with the rests. Writing the daily
summaries again took 8 seconds of work for three years of a watch and a phone (790,000 samples of steps and
energy). Moving five years of days sent without a time zone (16,000 figures among 540,000 samples) to the user's
zone took 15 seconds, at most 1.5 in a row. The log says
[`restate: pass done`](observability.md#logs) at the end.

What an old process stores after a user had their pass keeps the old rule, and nothing corrects it by
itself. Ask for a new pass over everyone when an old process may have written beside the new one: at the
end of a rolling upgrade, and after a rollback once the new version runs again:

```sh
docker compose --env-file .env -f deploy/docker-compose.yml exec ohs /ohs admin restate --all
```

A stored record that no longer opens (a damaged row, a lost key) stops the pass of its user. After more
than the life of a cached key the pass goes on without that part, a month or a day, and logs
`restate: part set aside`. This lists the parts; the command above tries them again once the cause is
repaired:

```sql
SELECT tenant_id, user_id, set_aside FROM ohs_sync.restates WHERE set_aside <> '{}';
```

With the Helm chart, see [Upgrading](helm.md#upgrading) there: a Job applies the migrations
before the new pods start.

### Nights that two applications recorded

Up to 0.6.0, when two applications recorded one Apple Health night (a watch and a sleep application),
their stages went to one session, which counted both: 16 hours of sleep for a night of 8. New nights are
right. The pass above cannot correct the stored ones, and reading the raw files again does not either,
because the stored stages do not say which application they came from. The raw files do. This command finds
these nights and writes them again from the files. It runs only when you ask for it:

```sh
DC="docker compose --env-file .env -f deploy/docker-compose.yml"
$DC exec ohs /ohs admin repair-nights                # shows what it would change, writes nothing
scripts/backup.sh                                    # then back up
$DC exec ohs /ohs admin repair-nights --apply
```

Every night is a transaction of its own, so you can stop it (Ctrl-C) and run it again for the rest, or take
`--limit 100` nights at a time, or one `--user <id>`. A second run finds nothing more to do. A night is written
again only when every stage it holds is found in the raw files; else it stays as it is and the command lists it. Raw
files are only read. A stage deleted since stays deleted. `--figures` also prints the time asleep before and
after: that is health data, so mind where the output goes. The repaired sessions have new ids, and no webhook is
sent. To go back, restore the backup.

### Records that were extended

Up to 0.6.0 a quantity record that its source sent again with a later end, such as a walk Health Connect extends,
took the new value and kept the first end. Both are in the raw files:
[read them again](self-hosting.md#operating-notes) with `AND o.provider = 'health_connect'` in the condition. Records are
de-duplicated and a deleted record stays deleted, so doing it twice changes nothing more.

### Remove the clear values from disk

Postgres does not erase a value it replaces: sealing writes a new version of every row and leaves
the clear one in the table file as a dead tuple, and a compressed TimescaleDB chunk keeps the old
compressed batch. Once `ohs vault status --check` passes, `ohs vault compact` rewrites them:

```sh
ohs vault compact --dry-run                 # what it would rewrite, dead rows and sizes
ohs vault compact                           # every sealed table, chunk by chunk
ohs vault compact --table quantity_samples  # one table
```

It runs `VACUUM FULL` on every chunk of the hypertables, on the plain tables that held clear
values and on the chunks of the `quantity_hourly` aggregate (refreshed first), compresses again a
chunk that was compressed, and prints a line per relation. It refuses while `ohs vault status`
counts anything clear (`--force` runs anyway).

- **Locks.** `VACUUM FULL` takes an `ACCESS EXCLUSIVE` lock on the relation it rewrites: reads and
  writes of that chunk wait. Chunks are rewritten one at a time, so each wait is short, but run it
  at a quiet time. `--lock-timeout` (default 30s) gives up on a relation another session holds.
- **Older transactions.** A rewrite keeps the row versions an open transaction may still read, on
  any database of the server. Compact waits for those older than itself, for `--lock-timeout` at
  most, and stops with an error rather than report a rewrite that removed nothing.
- **Disk.** A rewrite needs room for a new copy of the relation next to the old one: at most the
  size of the largest chunk or table, which `--dry-run` prints.
- **WAL, replicas and backups.** The rewrite removes the values from the live files only. WAL
  segments written before it, a WAL archive (point in time recovery), a replica's own WAL history
  and every backup taken before still hold them, until they are rotated or deleted. Take a fresh
  base backup after compact and expire the older ones. A rewrite writes the whole relation to the
  WAL, so expect a burst of WAL and of replication traffic.
- **Free space** inside the filesystem is not wiped either; that is a matter for disk or volume
  encryption.

### Schema version check

Since 0.4.0, `ohs serve` compares the schema version of the database (`ohs migrate version`)
with the one its binary migrates to (`ohs migrate latest`) before it starts any role, and exits
with a message naming both when they differ:

| The database is | `ohs serve` says | Do |
|---|---|---|
| behind the binary | `database schema is behind this binary ... run ohs migrate up` | `ohs migrate up`, or start with `ohs up` |
| ahead of the binary | `database schema is ahead of this binary` | run the release that migrated it, or restore the backup taken before the upgrade |
| dirty | `database schema is dirty` | [recover from the failed migration](#recover-from-a-failed-migration) |

The check runs at start only: a process that is already running keeps running when another one
migrates the database under it. That is what makes the order above matter. The safe order is
always: back up, migrate once, then start (or restart) every process on the new version. An old
process left running after the migration works only as long as the migration was additive; if
it restarts, it refuses to start until it runs the new version.

`ohs serve --allow-newer-schema` starts on a database that is ahead (never on one that is
behind or dirty) and logs a warning. It exists for one case: rolling the binary back without
restoring a backup. Use it only when the release notes of the newer version say its migrations
are additive.

**Expand, then contract.** From 0.4.0 the project writes its migrations so that the previous
release still runs on the new schema: a migration adds tables, columns, indexes or policies
(expand); a column or table the previous release still reads is only dropped or renamed one
release later (contract). A release whose migrations break that rule says so at the top of its
release notes, and then needs every process stopped before the migration.

### Recover from a failed migration

A migration that fails, or whose process is killed half way (an out of memory kill, a deadline
on a Kubernetes Job, a lost connection), leaves the schema marked dirty: `ohs migrate version`
prints `schema version N (dirty)`, where N is the migration `ohs migrate up` did not finish, and
`ohs migrate up`, `ohs up` and `ohs serve` all refuse to go on. Nothing clears the mark by
itself.

1. Find out why it stopped: the error `ohs migrate up` printed, the Postgres log. Report it if
   it is not a local cause (disk full, a timeout, a killed process).
2. If you have the backup taken before the upgrade and can afford to lose what was written
   since, restoring it is the simplest way back: [backup-and-restore.md](backup-and-restore.md).
3. Otherwise decide which version the schema is really at. Each migration file runs as one
   statement batch, and most of them are a single transaction, so a failed migration N has
   normally changed nothing: the schema is still at the version before N. Compare with
   `internal/db/migrations/<N>_*.up.sql` in the source of that release (`\d` in `psql` on the
   tables it touches). If part of it was applied, undo that part by hand, or finish it.
4. Record that version and clear the mark, then migrate again:

   ```sh
   ohs migrate force <version> --yes   # the version before N; 0 when N is the first migration
   ohs migrate up
   ohs migrate version                 # schema version <latest>, no "(dirty)"
   ```

   With compose: `docker compose --env-file .env -f deploy/docker-compose.yml run --rm ohs migrate force <version> --yes`.
   If you finished migration N by hand instead, force N itself.

`ohs migrate force` runs no migration and checks nothing about the tables: it only rewrites
the recorded version and clears the mark. It refuses to run without `--yes`, on a schema that
is not dirty (there is nothing to recover, and a wrong version would make the next
`ohs migrate up` run migrations again or skip some), and for a version that cannot be the
right one. The mark is set on the version a migration leads to, before it runs, so with
`N (dirty)` only three versions are accepted (the numbering has gaps, so the version before
0018 is 0015; `ls internal/db/migrations` shows them, and 0 stands for no migration applied):

| After | The mark is on | Force |
|---|---|---|
| a failed `ohs migrate up` to N | N | the version before N when nothing of N is applied (the usual case), or N once you finished it by hand |
| a failed `ohs migrate down --all` while it reverted M | N, the version before M (`0 (dirty)` when M is the first migration) | N once you finished reverting M by hand, or M, the version after N, once you undid the part that was reverted |

Within those three, forcing a version the schema is not really at still makes the next
`ohs migrate up` fail or, worse, skip a migration.

### Storage layout

The measurements are TimescaleDB hypertables. Since 0.4.0 (migration 0049):

- **Compression.** Unchanged: chunks of `quantity_samples` older than 30 days are compressed
  (since 0.1.0). `heartbeat_samples`, `ecg_samples` and `route_points` are not compressed: their
  duplicate check needs a unique index, which a compressed chunk cannot serve for a period
  delivered again.
- **Chunk interval.** New chunks of the sparse tables (`sleep_sessions`, `workouts`,
  `nutrition_logs`, `ecg_recordings`, `daily_summaries`) cover 30 days instead of 7, which
  divides the number of chunks a long history creates by four. Existing chunks keep their size.
  To pick another interval for new chunks:
  `SELECT set_chunk_time_interval('ohs_data.workouts', INTERVAL '90 days');`

### What the upgrade test checks

Every change to `main` runs [`test/upgrade/upgrade.sh`](../test/upgrade/upgrade.sh)
(`make upgrade-test`). It builds the last release from its tag, installs it on Postgres with
TimescaleDB, creates a tenant, a user and an upload token, and uploads the Apple Health test
export. Then it migrates that database to the new code and checks that:

- every migration applies on top of that data, and no table loses or gains rows (code catalogs
  may gain new codes);
- the server starts with `ohs up` and `/readyz` answers 200;
- the API key and the upload token issued by the old release still work;
- samples, sleep, workouts, daily summaries, coverage and the user record read back exactly as
  before (new fields may be added, none change);
- endpoints added since that release (freshness, webhooks, FHIR, Open mHealth, exports) answer
  for the old user, and a new upload is processed;
- the down migrations bring the schema back to the old release's version, the old release serves
  the same data again, and the new code migrates up once more;
- nothing the old release stored is left in clear after `ohs vault seal`, and the reads still
  return the same data.

It runs a second time from 0.3.0, the last release that stored health data in clear.

It covers one data source (Apple Health uploads) and the bundled database, not your provider
connections or a database tuned differently, so the backup above is still the safety net.
`OHS_UPGRADE_FROM=v0.0.1 make upgrade-test` tests from an older release.

## Backup and restore

`scripts/backup.sh` writes one archive with the database (`pg_dump`, run inside the database
container) and the raw files; `scripts/restore.sh` puts it back into a fresh or existing stack
and refuses an archive newer than the running release. Keep `.env` (it holds
`OHS_ENCRYPTION_KEY`) separately: without the key the stored OAuth tokens cannot be read. CI
tests the full cycle. See [Backup and restore](backup-and-restore.md) for what is in an
archive, a cron example, the S3 raw store, restore steps and how to verify a backup.

## Rotating secrets

- **Tenant API key.** Add a key, move your clients to it, then revoke the old one:

  ```sh
  DC="docker compose --env-file .env -f deploy/docker-compose.yml"
  $DC exec ohs /ohs admin tenant list
  $DC exec ohs /ohs admin key create --tenant <tenant id>
  $DC exec ohs /ohs admin key list --tenant <tenant id>
  $DC exec ohs /ohs admin key revoke --tenant <tenant id> --key <old prefix>
  ```

  Revoking the old key revokes the user tokens it minted; a token minted before 0.4.0 is tied
  to no key and keeps working until it expires. `key revoke` with a whole user token
  (`ohs_ut_...`) revokes that token.
- **`OHS_ENCRYPTION_KEY`.** Since 0.2.0, rotate it online: put the new key in `OHS_ENCRYPTION_KEY` and the
  old one in `OHS_PREVIOUS_ENCRYPTION_KEYS`, restart every process, run `ohs admin rekey`, then
  remove the old key once `ohs doctor` says nothing uses it. The whole procedure, and what
  happens when a step is skipped, is in [rotating the encryption key](key-rotation.md). On 0.1.0,
  and whenever the old key is not kept, replacing it leaves the stored OAuth tokens, webhook secrets
  and provider keys saved in the console unreadable: each user must connect the provider again.
  While the vault root key is derived from `OHS_ENCRYPTION_KEY` (the default), the old key also
  opens the tenant keys until `ohs admin rekey` has rewrapped them: losing it then loses every
  sealed health record.
- **Vault root key.** Set the new key (`OHS_VAULT_ROOT_KEY` or its file, the replaced one in
  `OHS_VAULT_ROOT_KEY_PREVIOUS`), run `ohs vault rotate root`, then restart every process.
  The same command moves a derived root key to one of its own. See
  [the vault root key](key-rotation.md#the-vault-root-key).
- **Provider secrets.** See the Withings note under operating notes below.
- **`POSTGRES_PASSWORD`** only applies when the database volume is first created. To change it
  later (also the way off the old default `ohs` of an install made before 0.4.0), run
  `ALTER USER ohs PASSWORD '...'` in `psql`, then update `.env` and recreate both containers:

  ```sh
  DC="docker compose --env-file .env -f deploy/docker-compose.yml"
  NEW=$(openssl rand -hex 24)
  $DC exec postgres psql -U ohs -d ohs -c "ALTER USER ohs PASSWORD '$NEW'"
  sed -i.bak "s|^POSTGRES_PASSWORD=.*|POSTGRES_PASSWORD=$NEW|" .env
  $DC up -d --wait
  ```

## Operating notes

- **Run `etl` somewhere.** User deletion is carried out by a worker that runs with the `etl`
  role. An `api` only deployment accepts `DELETE /v1/users/{id}` but never finishes it, and
  uploads are never processed, until a process with the `etl` role is running against the same
  database.
- **Deletion and providers.** Deleting a user revokes their provider grants on a best effort
  basis. If a provider is down, the user's data is still deleted and the revocation is logged as
  failed; the grant may then stay valid at the provider until the user removes it there.
- **After a crash.** A job interrupted mid-way is claimed again after 10 minutes. When only the
  database restarted, the jobs in flight are recorded as failed as soon as it is back and
  retried after their backoff (30 s for a first failure), not after 10 minutes. A failed job
  is retried with backoff and parked after 5 attempts (`parked_jobs` in the coverage report).
  An outage of the raw store or of the key provider does not count: its jobs stay pending, are
  tried again every minute, and finish on their own once it answers.
  A raw file whose row was never written (the process died between the two) is not requeued:
  the daily file scanner reports it, and the data comes back when the client retries the
  upload, or when the reclaimed pull job fetches that window again.
  Records that failed for a recoverable reason (mapping, unit, or a whole object that failed)
  are replayed by the drainer once per process start, so deploy the fix and restart. Lines of a
  type the connector does not know are skipped, not failed, so the drainer never replays them:
  re-process the user (below) once a release maps that type.
- **Database outages.** While Postgres cannot be reached, requests answer 503 with
  `Retry-After: 5`, and so does a database that does not answer at all within 10 s (the
  credential lookup is bounded; a new connection waits at most 10 s, or the URL's
  `connect_timeout`). `/readyz` answers 503 within 3 s.
- **Long outages.** The orphan scanner only looks at raw objects from the last 7 days. After an
  outage longer than that, raw objects that were stored but never queued stay unprocessed. Requeue
  them with this SQL, run once in `psql` (it queues every raw object that has no job; the
  tier matches what the scanner uses):

  ```sql
  INSERT INTO ohs_sync.etl_jobs (tenant_id, user_id, provider, key, tier)
  SELECT o.tenant_id, o.user_id, o.provider, o.key,
         CASE WHEN o.provider = 'apple_health' THEN 'high_freq' ELSE 'standard' END
  FROM ohs_sync.raw_objects o
  WHERE o.created_at < now() - interval '1 minute'
    AND NOT EXISTS (SELECT 1 FROM ohs_sync.etl_jobs j WHERE j.key = o.key);
  ```
- **Re-processing a user from the raw files.** Raw payloads are never rewritten, so after a
  mapper fix (a new type mapped, a unit corrected) a user's data can be built again from them.
  Queue one ETL job per raw object of the user, run once in `psql` with the two ids filled in
  (objects that already have a job waiting are left alone):

  ```sql
  INSERT INTO ohs_sync.etl_jobs (tenant_id, user_id, provider, key, tier)
  SELECT o.tenant_id, o.user_id, o.provider, o.key,
         CASE WHEN o.provider = 'apple_health' THEN 'high_freq' ELSE 'standard' END
  FROM ohs_sync.raw_objects o
  WHERE o.tenant_id = '<tenant id>' AND o.user_id = '<user id>'
    AND NOT EXISTS (SELECT 1 FROM ohs_sync.etl_jobs j
                    WHERE j.key = o.key AND j.status IN ('pending', 'running'));
  ```

  Records are de-duplicated by content hash, so what was already stored is not stored twice,
  and the coverage report's `pending_jobs` shows the progress. Rows the old mapper wrote are not
  removed: if the fix changes what identifies a record (its type name, its value after
  conversion), the old row stays beside the new one until you delete it. Drop the `user_id`
  condition to re-process a whole tenant.

  This SQL does not bring back the types a release maps later for history loaded with
  `ohs import apple-health`: the importer never sent them, so no raw file holds them. Run the
  import again on the same file with the new version. The parts already received answer
  `already stored`. If a part is refused with 409, pass a new `--batch`: records are still
  de-duplicated by content.
- **Rotating a provider secret.** The Withings client secret also signs the notification URLs
  registered with Withings. After a rotation every connected user has to be subscribed again, or
  their notifications are refused (pulls keep working every 6 hours). See
  [connectors/withings.md](connectors/withings.md#6-rotating-the-client-secret).
- **MCP over a redirecting URL.** `ohs mcp` does not follow redirects. Set `OHS_MCP_URL` to the
  final https URL of the instance, see [mcp.md](mcp.md).
- **OAuth state is not bound to a browser session.** A consent link is single use and expires
  after 10 minutes, but whoever completes it connects the account they sign in with to the
  user it was minted for. Tenants must hand an authorize URL only to the user it belongs to,
  and never post it somewhere others can open it.
- **Compression.** Chunks of `quantity_samples` older than 30 days are compressed by a
  TimescaleDB background job. Late data for an old period (a re-upload, a history import) is
  written to the uncompressed part of the chunk and folded in when the job runs again.
  `SELECT * FROM chunk_compression_stats('ohs_data.quantity_samples')` shows the sizes before
  and after.
- **Hourly statistics.** A TimescaleDB job refreshes the `quantity_hourly` continuous
  aggregate every 5 minutes, recomputing only the hours that changed, so late data and
  deletions (an erased user included) leave the statistics within about 5 minutes. On an
  existing install its first run builds the whole history once (about 11 s for 10 million
  samples in our test). `SELECT * FROM timescaledb_information.job_stats` shows its runs.
- **Large uploads.** An instance processes a bounded number of uploads at once
  (`OHS_INGEST_CONCURRENCY`, default 8, 2 on the Pi), a tenant past its share
  (`OHS_INGEST_TENANT_CONCURRENCY`) only while a reserve stays free for the others, and answers
  503 with `Retry-After` above either; clients retry. A part is decompressed to check it, up to 64 MiB (`OHS_INGEST_MAX_DECOMPRESSED_MIB`), so
  a gzip bomb costs a fraction of a second of one slot, not the instance.
- **Slow and idle clients.** A request, its body included, must arrive within 2 minutes (an
  upload part within 5, a notification within 30 s), and at most `OHS_MAX_CONNECTIONS`
  connections (default 4096) are open at once. A client that sends its headers and then a byte
  every few seconds used to hold its connection for as long as it kept sending, on any route
  and without a key.
- **Rate limits on the provider-facing routes.** Notifications and OAuth callbacks over the
  limits answer 429 with `Retry-After`; see [rate limits](self-hosting.md#rate-limits). Behind a
  reverse proxy, set `OHS_TRUSTED_PROXIES`, or every request counts against the proxy's address.
- **Rate limits on the authenticated API.** One credential gets 200 requests a second with
  bursts of 2,000 per `api` process (`OHS_RATE_LIMIT_API`), and an address that keeps
  presenting refused keys or tokens gets 429 for them (`OHS_RATE_LIMIT_AUTH_FAILURES`), so a
  runaway client costs no database work and a key guesser one lookup a guess, with no audit
  row. Behind a reverse proxy the second limit needs `OHS_TRUSTED_PROXIES` too. A load test from one key needs
  `OHS_RATE_LIMIT_API=0`, or a higher value, on the instance under test.

### Metrics

`/metrics` serves Prometheus counters for the whole instance (requests by route, ingest load, ETL
queues, sync state by provider), never per-tenant data. It is still information about your
instance, so it is closed unless you open it one of two ways:

- **A token** (`OHS_METRICS_TOKEN`): the API listener serves `/metrics` to a scrape that sends
  `Authorization: Bearer <token>`, and answers 401 otherwise. In Prometheus:

  ```yaml
  scrape_configs:
    - job_name: ohs
      authorization:
        credentials_file: /etc/prometheus/ohs-metrics-token
      static_configs:
        - targets: ["ohs:8080"]
  ```

- **A private address** (`OHS_METRICS_LISTEN`, for example `127.0.0.1:9464` or an address on
  your monitoring network): `/metrics` moves off the API listener to that address. Whoever can
  reach the address can scrape it, unless `OHS_METRICS_TOKEN` is also set. Never publish that
  port.

With neither, `/metrics` answers 403 and names the two settings. `OHS_METRICS=false` removes the
route altogether.
A process without the `api` role (`OHS_ROLES=collect`, `etl`) has no API listener: it serves
`/healthz`, `/readyz` and its own `/metrics` on `OHS_OPS_LISTEN` (`127.0.0.1:8081` by default),
without a token. Scrape each worker there, and never publish that port either.

[observability.md](observability.md) lists the metrics, the health checks of the workers, and
how to turn on OpenTelemetry traces.
