# Admin API: tenants and their keys

One instance can serve several teams, studies or applications, each in its own tenant: users,
data, connections, webhooks, the audit log and API keys belong to one tenant and no other key
sees them. `ohs admin tenant create` makes a tenant from a shell on the server. The routes below
do the same over HTTP, so your own tooling (a script, an internal portal where a team signs up,
an infrastructure pipeline) can create a tenant per team, hand out and revoke its keys, watch its
pipeline, choose its providers, give it a demo user and read its data for support, without the
database credentials.

## The admin key

Every route here takes a key of an [instance admin](console.md#the-instance-admin) tenant, the
same keys that manage the provider settings. Any other tenant key gets 403, and so does a user
token.

An admin key can create a key for any tenant, so whoever holds it can reach every tenant's data.
Treat it like the database password: keep it on a server, never in a browser or a mobile app,
and give your tooling a tenant of its own:

```sh
ohs admin tenant create --name tooling --admin   # prints the tooling tenant's first key, once
```

Rotate that key with the routes below (create a new key for the tooling tenant, deploy it,
revoke the old one). A key cannot revoke itself, so the tooling cannot lock itself out.

### What an admin key can do, and a reduced one

An admin key is an API key like any other: it holds [scopes](api.md#key-scopes). The routes
here need `admin:read` for a `GET` and `admin:write` for everything else, whatever the route
does for the tenant it names. A key of an admin tenant created without scopes holds `*`: it
reaches every tenant, as before version 0.4.0.

Two reduced admin credentials exist:

```sh
# Reads every tenant (dashboards, support), changes nothing.
ohs admin key create --tenant $TOOLING --scopes admin:read
# A key of the admin tenant that is no admin at all: its own tenant's users and data only.
ohs admin key create --tenant $TOOLING --scopes users:read,data:read
```

`admin:read` still reads every tenant's health data through the tenant routes below.
`admin:write` is power over the instance: it creates a key with any scope for any tenant, the
admin tenant included, so it is `*` in practice. There is no admin credential limited to one
tenant other than that tenant's own key: for that, create a key for the tenant
(`POST /v1/admin/tenants/{tenant_id}/keys` with the scopes you want) and use it on the tenant
routes.

## Routes

| Route | Answer |
|---|---|
| `GET /v1/admin/tenants` | `{"data": [tenant, ...], "next_cursor": ...}`, oldest first, paged with `limit` (1 to 1000, default 100) and `cursor` like `GET /v1/users` |
| `POST /v1/admin/tenants` | 201, a new tenant and its first key: body `{"name": "..."}` |
| `GET /v1/admin/tenants/{tenant_id}` | One tenant |
| `DELETE /v1/admin/tenants/{tenant_id}` | 200 or 202, the tenant deleted, with its users when `erase_users=true`; see [Delete a tenant](#delete-a-tenant) |
| `GET /v1/admin/tenants/{tenant_id}/pipeline` | The tenant's pipeline, the answer its own key gets from `GET /v1/pipeline` |
| `GET /v1/admin/tenants/{tenant_id}/keys` | `{"data": [key, ...]}`, the tenant's keys, revoked ones included, oldest first |
| `POST /v1/admin/tenants/{tenant_id}/keys` | 201, a new key for the tenant |
| `DELETE /v1/admin/tenants/{tenant_id}/keys/{key_id}` | 204, the key is revoked |
| `POST /v1/admin/tenants/{tenant_id}/demo-user` | 201 or 200, a user of the tenant filled with [synthetic data](demo.md) |
| `GET /v1/admin/tenants/{tenant_id}/providers` | `{"data": [provider, ...]}`, every provider of the instance with the tenant's switch |
| `PATCH /v1/admin/tenants/{tenant_id}/providers/{provider}` | The provider, turned off or back on for the tenant: body `{"enabled": false}` |
| `GET /v1/admin/tenants/{tenant_id}/providers/{provider}/keys` | The tenant's own keys for the provider, never their values |
| `PUT /v1/admin/tenants/{tenant_id}/providers/{provider}/keys` | The tenant's own keys, set or replaced: body `{"keys": {"CLIENT_ID": "...", "CLIENT_SECRET": "..."}}` |
| `DELETE /v1/admin/tenants/{tenant_id}/providers/{provider}/keys` | The tenant's own keys removed: it goes back to the instance's |
| `/v1/admin/tenants/{tenant_id}/users...`, `/webhooks...`, `/pipeline/...`, `/deletions/{job_id}`, `/audit` | The tenant's own API, run with the admin key: the answer of the tenant route of the same name, listed in [Run a tenant's API](#run-a-tenants-api) |

A tenant is:

```json
{
  "id": "3f6c1a8e-2b4d-4e7f-9a1c-5d8e0b2f4a61",
  "name": "Team Blue",
  "admin": false,
  "created_at": "2026-10-17T09:12:44.120511Z",
  "active_keys": 1,
  "status": "active"
}
```

`status` is `active`, or `deleting` while the users of a tenant being deleted are erased.

`active_keys` counts the keys that are neither revoked nor expired. A key is the object of
`GET /v1/keys`: `id`, `prefix` (the first 12 characters, kept to tell keys apart), `created_at`,
`last_used_at`, `revoked_at`, `expires_at` (null for a key that does not expire), `scopes`
(what the key may do, `["*"]` for everything) and `current`,
true only for the key making the call (so only when you list your own tenant's keys). A key
just created also has `key`, the whole secret, in that answer only.

`POST /v1/admin/tenants/{tenant_id}/keys` takes an optional body `{"expires_at": "<RFC 3339
time>", "scopes": ["users:read", "data:read"]}`. With `expires_at` the key is refused from
that time on; a time that is not in the future is a 400. With `scopes` the key does only what
they allow (the [list](api.md#key-scopes)); without, everything. An unknown scope is a 400. An
admin grants any scope, one its own key does not hold included.
Revoking a key also revokes the user tokens it minted.

An unknown `tenant_id` or `key_id`, a malformed one, or a key of another tenant is a 404. Errors
are [problem details](api.md#conventions):

```json
{ "type": "about:blank", "title": "Not Found", "status": 404, "detail": "tenant not found", "request_id": "..." }
```

## Create a tenant

```sh
curl -s -X POST "$OHS/v1/admin/tenants" -H "Authorization: Bearer $ADMIN_KEY" \
  -H 'Content-Type: application/json' -d '{"name":"Team Blue"}'
```

```json
{
  "id": "3f6c1a8e-2b4d-4e7f-9a1c-5d8e0b2f4a61",
  "name": "Team Blue",
  "admin": false,
  "created_at": "2026-10-17T09:12:44.120511Z",
  "active_keys": 1,
  "key": {
    "id": "8d2e4f60-1a3b-4c5d-8e9f-0a1b2c3d4e5f",
    "prefix": "ohs_sk_2dybB",
    "created_at": "2026-10-17T09:12:44.120511Z",
    "last_used_at": null,
    "revoked_at": null,
    "current": false,
    "key": "ohs_sk_..."
  }
}
```

The name is trimmed, then must be 1 to 100 characters with no control character (400
otherwise). The body takes nothing else: a tenant made here is never an instance admin. Making
one stays `ohs admin tenant create --admin` or `ohs admin tenant admin`, run on the server.

The answer carries `Location: /v1/admin/tenants/{id}` and `Cache-Control: no-store`. The key is
shown this once and never stored in clear: hand it to the team, or store it in your own secret
store, before you do anything else.

## Keys

```sh
# A second key, to rotate: deploy it, then revoke the old one.
curl -s -X POST "$OHS/v1/admin/tenants/$TENANT/keys" -H "Authorization: Bearer $ADMIN_KEY"
curl -s "$OHS/v1/admin/tenants/$TENANT/keys" -H "Authorization: Bearer $ADMIN_KEY"
curl -s -X DELETE "$OHS/v1/admin/tenants/$TENANT/keys/$KEY_ID" -H "Authorization: Bearer $ADMIN_KEY"
```

`POST .../keys` takes no body (or `{}`, or the `expires_at` and `scopes` above) and answers the new key with its secret, 201,
`Cache-Control: no-store`. `DELETE` answers 204; revoking a revoked key succeeds again. The key
making the call cannot be revoked (409): revoke it with another key of its tenant. Nothing stops
you from revoking a tenant's last key: `POST .../keys` makes a new one.

## Pipeline

`GET /v1/admin/tenants/{tenant_id}/pipeline` answers what the tenant's own key gets from
`GET /v1/pipeline`: users, sources, sync runs, processing jobs, raw data stored in the last 24
hours, webhook endpoints and deliveries. Counts only, never a health value. See
[api.md](api.md#running-the-instance).

## Demo user

```sh
curl -s -X POST "$OHS/v1/admin/tenants/$TENANT/demo-user" -H "Authorization: Bearer $ADMIN_KEY" \
  -H 'Content-Type: application/json' -d '{"external_ref":"demo-user","days":30}'
```

```json
{
  "user": { "id": "2b9e...", "external_ref": "demo-user", "status": "active", "created_at": "..." },
  "days": 30,
  "rows_written": 14923,
  "persona": "mix"
}
```

What `ohs seed --demo --tenant <id>` does, through the same code: the tenant's user with this
`external_ref` is reused, or created, then filled with `days` days of made-up data, ending
yesterday. Every record carries `{"synthetic": true}`; [demo.md](demo.md) says what is written.
Every member is optional:

- `persona` is the kind of person: `mix` (the default, one person seen through six sources),
  `runner`, `sleep` or `weight`, each with its own sources and figures
  ([demo.md](demo.md#personas)). Any other value is a 400 that lists them.
- `external_ref` is 1 to 255 bytes. By default `demo-user` for `mix` and `demo-<persona>` for
  the others (`demo-runner`), so each persona fills a user of its own.
- `days` is 1 to 90 (default 30).

`user` is the object `POST /v1/users` answers, `persona` the persona written.

The answer is 201 when the user was created, 200 when it existed. `rows_written` counts the rows
this call stored: running it again adds nothing for the days already there (0), and on a later
day adds the new days. 30 days take about a second, 90 days a few seconds. A user with that
`external_ref` being deleted is a 409.

The team reads the data with its own key, like any user's: `GET /v1/users/{id}/daily`,
`/sleep`, FHIR, exports. The admin key does not see it on those routes (404), since the user is
not in the admin's tenant; it reads it through [the admin tenant routes](#run-a-tenants-api).

## Providers per tenant

The instance runs a provider for every tenant: its keys are the instance's, set in the
[provider settings](console.md). An admin can narrow that, tenant by tenant: a team that has
not signed the provider's terms, a study that collects from one wearable only.

```sh
curl -s "$OHS/v1/admin/tenants/$TENANT/providers" -H "Authorization: Bearer $ADMIN_KEY"
curl -s -X PATCH "$OHS/v1/admin/tenants/$TENANT/providers/oura" -H "Authorization: Bearer $ADMIN_KEY" \
  -H 'Content-Type: application/json' -d '{"enabled":false}'
```

```json
{
  "slug": "oura",
  "name": "Oura",
  "kinds": ["oauth"],
  "instance_status": "active",
  "enabled": false,
  "own_keys": false,
  "available": false,
  "updated_at": "2026-10-17T09:30:02.481190Z"
}
```

The list holds every provider the instance knows, in the order of `GET /v1/admin/providers`.
`instance_status` is the provider's status there (`active`, `off`, `not_configured`, `error`,
`built_in`). `enabled` is the tenant's switch: true unless an admin turned it off, the default
for every tenant and every provider, new ones included. `own_keys` is true while the tenant has
[keys of its own](#a-tenants-own-provider-keys) for the provider. `available` is true when the
tenant's users can use the provider now: the switch is on and either the tenant's own keys run,
or the tenant has none and the instance runs the provider (`active` or `built_in`). `updated_at`
is the last change of the switch, null when it was never set.

`PATCH` takes `{"enabled": true}` or `{"enabled": false}`, nothing else (400 otherwise), and
answers the provider as listed. It can be set for a provider the instance does not run yet, so
the tenant does not get it when it is turned on. An unknown tenant or provider is a 404. The
change applies at once on the instance that answered and within 30 seconds on the others.

While a provider is off for a tenant:

- `GET /v1/providers` leaves it out, for the tenant's keys and user tokens, and the
  [hosted connect page](connect-page.md) does not offer it.
- Starting a connection, a connect session that names it, the connect page's button and the
  OAuth callback of a consent already started answer 403, `detail` saying the provider is turned
  off for this tenant. A callback with a `redirect_uri` goes back with `status=error`. The code is
  never exchanged.
- Sync now answers 409, and the scheduler plans no pull. A pull already queued ends `cancelled`
  without reaching the provider; it is not a failure of the connection and is not retried.
  Provider notifications are still answered, and dropped for the tenant.
- Uploads (`/v1/ingest/...`) and self reports answer 403, before anything is stored.

Nothing is deleted: the connections stay, with their tokens, and the data stored stays readable.
Turned back on, the next scheduled pull reaches back to the connection's last successful sync,
up to 7 days, like after an outage.

## A tenant's own provider keys

The instance's provider keys serve every tenant, and every user sees the instance's application
on the provider's consent screen. A tenant can bring its own instead: a team with its own
Withings or Oura developer account, whose users should see the team's application, or whose
provider quota should be its own. Its users then connect through the tenant's keys; every other
tenant keeps the instance's.

```sh
curl -s -X PUT "$OHS/v1/admin/tenants/$TENANT/providers/withings/keys" -H "Authorization: Bearer $ADMIN_KEY" \
  -H 'Content-Type: application/json' \
  -d '{"keys":{"CLIENT_ID":"...","CLIENT_SECRET":"..."}}'
curl -s "$OHS/v1/admin/tenants/$TENANT/providers/withings/keys" -H "Authorization: Bearer $ADMIN_KEY"
curl -s -X DELETE "$OHS/v1/admin/tenants/$TENANT/providers/withings/keys" -H "Authorization: Bearer $ADMIN_KEY"
```

```json
{
  "provider": "withings",
  "set": true,
  "status": "active",
  "error": null,
  "client_id": "8f2c...91ab",
  "keys": [
    { "name": "CLIENT_ID", "required": true, "secret": false, "set": true },
    { "name": "CLIENT_SECRET", "required": true, "secret": true, "set": true }
  ],
  "urls": {
    "redirect": "https://ohs.example.com/oauth/withings/callback",
    "inbound": "https://ohs.example.com/inbound/withings"
  },
  "created_at": "2026-10-18T08:02:11.507301Z",
  "updated_at": "2026-10-18T08:02:11.507301Z",
  "updated_by": "8d2e4f60-1a3b-4c5d-8e9f-0a1b2c3d4e5f",
  "reauth_required": 0
}
```

No value is ever served back: `client_id` shows the first and last four characters, each key
whether it is set. `keys` lists every key the provider takes, the same names as its
`OHS_<PROVIDER>_*` variables (`GET /v1/admin/providers`). `status` is `active` (the tenant's new
connections use them), `error` (they do not run, see `error`) or `not_set`. `urls` are the
addresses to register in the tenant's application at the provider: the instance's, the same for
every tenant, since the OAuth state of a consent already names the tenant. `reauth_required`,
in the answers of `PUT` and `DELETE` only, counts the connections the change set `needs_reauth`.

- **`PUT`** replaces the tenant's keys whole: give every required key (400 otherwise, like an
  unknown key name). The provider's own rules check them before anything is stored (422 with
  the reason). They are sealed with `OHS_ENCRYPTION_KEY`, like the instance's keys saved in the
  console, rotated by `ohs admin rekey` and counted by `ohs doctor`. They apply at once on the
  instance that answered and within 30 seconds on the others. Only OAuth providers take keys:
  a device source answers 409.
- **A provider the instance has no keys for** becomes available to that tenant alone: it shows in
  its `GET /v1/providers`, its connect page and the scheduler's pulls, and in no other tenant's.
- **A connection keeps the keys it was made with**: its refreshes, pulls, notifications and
  revocation use them, whatever the tenant sets later. New keys with the same `CLIENT_ID`,
  `REGION` and `ENVIRONMENT` are the same application (a secret rotated): the connections carry
  on with the new secret. Keys naming another application set the connections made with the old
  ones `needs_reauth`, since its server does not refresh grants the other one issued.
- **`DELETE`** sends the tenant's new connections back to the instance's keys (or makes the
  provider unavailable to it, when the instance has none). Its connections made with the removed
  keys are set `needs_reauth`, broken for `needs_reauth`, with a `connection.needs_reauth`
  webhook event each and their pending pulls parked, as when a provider revokes a grant; consents
  started with those keys and not completed are dropped. Connecting the user again (the
  [connect page](connect-page.md) offers it) uses the keys in force then. Nothing is
  unsubscribed or revoked at the provider: the keys to do it are gone, and the tenant's
  application stops being called. 404 when the tenant had none.
- **Keys that do not run** (sealed under an encryption key the instance no longer has, or
  refused by the provider) leave the tenant without the provider rather than send its users to
  the instance's application: set them again, or remove them.
- **Notifications** reach the instance's single `/inbound/{provider}` URL for every tenant.
  Each set of keys verifies them in turn (the instance's, then each tenant's, for providers
  that sign with the client secret such as Withings), and a notification goes only to the
  connections made with the keys that verified it. Where the notification URL is set per
  application (in the provider's developer portal, or with one subscription per application
  such as Strava's), set it in the tenant's application too, as for the instance's.
- The tenant's own switch still applies: a provider turned off for the tenant stays off,
  whatever its keys.

## Run a tenant's API

Support, or a portal that runs a team's projects behind its own sign in, uses a tenant's API
with the admin key, without asking the team for its own:

```sh
curl -s "$OHS/v1/admin/tenants/$TENANT/users" -H "Authorization: Bearer $ADMIN_KEY"
curl -s "$OHS/v1/admin/tenants/$TENANT/users/$USER_ID/daily?start=2026-10-01" -H "Authorization: Bearer $ADMIN_KEY"
curl -s -X POST "$OHS/v1/admin/tenants/$TENANT/webhooks" -H "Authorization: Bearer $ADMIN_KEY" \
  -H 'Content-Type: application/json' -d '{"url":"https://app.example.com/hooks"}'
```

Each route is the tenant route after `/v1/admin/tenants/{tenant_id}`, served by the same code:
the same body and query parameters (`start`, `end`, `view`, `type`, `cursor`, `limit` and the
others), the same answer, the same errors, as the tenant's own key would get. A `Location` in
the answer points at the admin route (`/v1/admin/tenants/{tenant_id}/webhooks/{id}`).
`Idempotency-Key` works on `POST .../users` as on `POST /v1/users`. An unknown tenant is a 404
(`tenant not found`), a user of another tenant a 404 (`user not found`), the admin's own users
included. It gives the admin key nothing it could not do already, since it can mint a key for
any tenant: it spares minting one, and the tenant's log names the admin.

| Routes after `/v1/admin/tenants/{tenant_id}` | Same as |
|---|---|
| `GET /users`, `POST /users`, `GET /users/{id}`, `DELETE /users/{id}`, `GET /deletions/{job_id}` | [Users](api.md#users) |
| `GET /users/{id}/daily`, `/samples`, `/samples/stats`, `/sleep`, `/workouts`, `/nutrition`, `/coverage` | [Reading data](api.md#reading-data) |
| `GET /users/{id}/connections`, `/freshness`, `/sync-runs`, `/sync-runs/{run}`; `POST /users/{id}/connect-sessions`, `/connections/{provider}/sync`, `/sync-runs/{run_id}/retry`, `/connections/{provider}/sync-runs/retry`; `DELETE /users/{id}/connections/{provider}` | [Connecting a provider](api.md#connecting-a-provider), [the connection page](connect-page.md), [sync history](sync-health.md) |
| `/webhooks` and every route under it: create, list, read, change, delete, `rotate-secret`, `test`, deliveries, `retry`, `replay` | [Webhooks](webhooks.md) |
| `GET /pipeline/sync-runs`, `/pipeline/etl-jobs`; `POST /pipeline/etl-jobs/retry`, `/pipeline/etl-jobs/{job_id}/retry` | [Running the instance](api.md#running-the-instance) |
| `GET /audit` | The tenant's [audit log](audit-log.md) |

`GET /v1/admin/tenants/{tenant_id}/pipeline` is the [pipeline](#pipeline) above.

Each request is recorded twice, like a change (see [Audit](#audit)). On the admin's tenant, like
any request: the action of the tenant route (`user.create`, `data.read`, `webhook.write`,
`connection.sync` and the others), the `tenant_id` in `detail`, never the user, who is not one
of the admin's. On the tenant served: actor type `admin`, actor id `api_key:` and the admin
key's id, the same action, the user of the path in `user_id` and the admin's tenant in `detail`
(`admin_tenant_id`, with `provider` or `job_id` when the path names one), so the team sees in
its own log who read or changed what, and when. A request on the admin's own tenant through
these routes is recorded once, on that tenant, with the user: a second event there would count
every request twice in one log. A request the tenant route refuses (400, 404 for a user, 409) is
recorded with its status; one for an unknown tenant is recorded on the admin's tenant only.

## Delete a tenant

```sh
# What would go, nothing changed:
curl -s -X DELETE "$OHS/v1/admin/tenants/$TENANT?dry_run=true" -H "Authorization: Bearer $ADMIN_KEY"
# The deletion, its name typed again; erase_users=true when it still has users:
curl -s -X DELETE "$OHS/v1/admin/tenants/$TENANT?confirm=Team%20Blue&erase_users=true" \
  -H "Authorization: Bearer $ADMIN_KEY"
```

```json
{
  "tenant": { "id": "...", "name": "Team Blue", "admin": false, "created_at": "...", "active_keys": 0, "status": "deleting" },
  "status": "deleting",
  "users": 12,
  "connections": 9,
  "raw_files": 4310,
  "keys_revoked": 2
}
```

- `confirm` is the tenant's name, exactly (400 otherwise). A dry run (`dry_run=true`) needs none:
  it answers 200 with `status` `planned` and the counts, and changes nothing.
- A tenant with no user goes at once, with its keys, webhooks and provider settings: 200,
  `status` `deleted`.
- A tenant with users is refused (409) unless `erase_users=true`. Then its keys are revoked, its
  users are marked deleting and one deletion job per user is queued, in one transaction, and the
  answer is 202, `status` `deleting`. The deletion worker erases each user as
  `DELETE /v1/users/{id}` does (provider connections revoked, raw files, rows and vault keys
  removed), then removes the tenant. Until then it is listed with `status` `deleting`, its data
  can be read through the [tenant routes](#run-a-tenants-api), and nothing new is made in it: a
  new user, key or demo data, or any change through the tenant routes, is a 409. Asking again
  answers 202 and changes nothing.
- Refused with 409: the tenant of the key making the call, the `OHS_BOOTSTRAP_TENANT` tenant
  (made again at every start), the last tenant of the instance and the last instance admin
  tenant. Tenants being deleted do not count as the one left. This keeps a tenant to manage the
  instance and the [first-run setup](setup.md) closed.

From a shell on the server, `ohs admin tenant delete --tenant <id> --confirm <name>
[--erase-users] [--dry-run]` does the same, with the same safeguards.

The deletion is recorded as `tenant.delete` on the admin's tenant, like any request, and on the
deleted tenant, with its `name`, the `status` and the counts in `detail`; that event outlives the
tenant. The worker adds `user.erased` for each user and `tenant.erased` when it removes the
tenant. Deleting a tenant does not ask the providers to delete what they hold, as deleting a
user does not.

## Retries

`POST /v1/admin/tenants` and `POST .../keys` do not honour `Idempotency-Key`, like `POST /v1/keys`
and token minting: replaying the answer would mean storing the secret. If a call fails without
an answer, list the tenants (or the keys), and revoke a key you never received. The demo user
route can be repeated as it is.

## Audit

Each request is recorded in the admin tenant's [audit log](audit-log.md), like any request:
`tenant.create`, `tenant.delete`, `key.create`, `key.revoke`, `data.write` (the demo user), `tenant.provider` and
`tenant.provider_keys` for the changes, `config.read` for the reads of tenants, keys, pipelines and providers, the
action of the tenant route for the [tenant routes](#run-a-tenants-api), with the `tenant_id` of
the path in `detail`.

The tenant that was changed gets an event of its own, so its log tells the whole story: actor
type `admin`, actor id `api_key:` followed by the admin key's id, the action above, and in
`detail` the admin's tenant (`admin_tenant_id`) with the key's `key_id` and `key_prefix` (never
the key), for the demo user its `user_id`, `days`, `persona`, `rows_written` and
`user_created`, for a provider switch its `provider` and `enabled`, for the tenant's own keys its
`provider`, `set` (true for a `PUT`, false for a `DELETE`) and `reauth_required`, never a key. A
tenant, key, switch or provider keys change and its event are written together: if the event
cannot be written, nothing changes. A
request through the tenant routes gets an event too, with the user of the path.

## Not here

- Renaming a tenant.
- Making a tenant an instance admin, or clearing the mark: `ohs admin tenant admin`.
- The [admin console](console.md) shows the tenant of the key signed in, until an admin session
  switches tenant with `PUT /console/session/tenant` (body `{"tenant_id": "..."}`, a session of an
  instance admin tenant, key with `admin:read`; 404 for an unknown tenant). It is a console session
  route, not a bearer route: a request with a bearer key answers 401. The switch is recorded as
  `session.tenant`, see [audit-log.md](audit-log.md#console-sessions).
- The server SDKs leave these routes out, as they do the provider settings; their types
  (`AdminTenant`, `CreatedAdminTenant`, `TenantDeletion`, `DemoUser`, `AdminTenantProvider`,
  `AdminTenantProviderKeys`) are generated. The
  tenant routes answer the types of the routes of the same name.
- The tenant routes not listed above (FHIR, Open mHealth, exports, the archive, consents,
  shares, tags, tokens, uploads, the tenant's keys): use a key of the tenant, made with
  `POST .../keys`.
