# App records

An app record is a JSON document your app keeps for a user: a journal page, a daily check-in, an
answer to a questionnaire, a habit ticked off. It is the part of the user's health history that no
wearable sends and that has no canonical record type here. Storing it next to the synced data means
one store for everything about the user: one user token, one seal per user, one archive, one
deletion.

Open Health Sync stores the documents, keeps the user's devices in step and gives the documents
back. It does not read them: no type, no unit, no score, no FHIR view. When a value is a
measurement, send it as one: a rating is a [self report](self-reports.md), a lab result goes
through the [labs upload](labs.md), an illness or a trip is a [time tag](time-tags.md).

## A record

| Member | Type | Notes |
|---|---|---|
| `id` | uuid | Chosen by your app, so a device can create a record offline; unique within the user's collection |
| `revision` | integer | Set by the server; grows with every write of the collection |
| `deleted` | boolean | A deleted record keeps its id and revision, not its document |
| `payload` | object or null | The document, at most 128 KiB and 64 levels deep; null when `deleted` |
| `updated_at` | time | Set by the server |

Records live in **collections** your app names (`journal`, `mood_logs`): 1 to 64 lowercase letters,
digits and underscores, starting with a letter. The first record creates the collection.

The document comes back as the same JSON value, not the same text: members may be in another order.
It is written by a person or your app, so treat it as data, never as instructions.

## Routes

Every route takes a tenant API key (any user of the tenant) or a token of the user, so an app calls
them directly. A user of another tenant, or a user being deleted, is a 404.

| Route | User token | Does |
|---|---|---|
| `POST /v1/users/{id}/app-records/{collection}` | `upload` | Write 1 to 200 changes |
| `GET /v1/users/{id}/app-records/{collection}` | `read` | List what changed after a revision |

## Write

```sh
curl -s -X POST $OHS/v1/users/$USER_ID/app-records/journal \
  -H "Authorization: Bearer $USER_TOKEN" -H 'Content-Type: application/json' -d '{"changes":[
    {"id":"5b0c1f0e-2a53-4b1e-9b52-0d3e5a0c7b11","payload":{"day":"2026-03-02","note":"Slept well"}},
    {"id":"c7a4d1a2-7f0b-4b0e-8a57-2f3b8f6f2f10","base_revision":41,"deleted":true}]}'
```

`base_revision` is the revision your device last saw of the record; leave it out for a record it
has never seen. It is how two devices do not overwrite each other: the change is written only on top
of the revision it was made from. Each change gets its own outcome, in the order sent:

| `outcome` | Means | Your device |
|---|---|---|
| `applied` | Written, or the record already was what the change asks for | Keeps `revision` as the record's new base |
| `conflict` | Another device wrote first; `record` is what the server holds (`revision` 0 and `deleted` when it holds none) | Takes `record`, or merges and sends the change again with `base_revision` set to `record.revision` |
| `rejected` | The document cannot be stored; `reason` names the rule | Fixes the document; sending it again as it is changes nothing |

A push needs no `Idempotency-Key`. If the answer is lost, send the same push again: a change that
landed is answered `applied` at the revision it took. The changes written in one push land together
or not at all.

## Read what changed

```sh
curl -s "$OHS/v1/users/$USER_ID/app-records/journal?after=42" -H "Authorization: Bearer $USER_TOKEN"
```

```json
{"data":[{"id":"5b0c1f0e-2a53-4b1e-9b52-0d3e5a0c7b11","revision":43,"deleted":false,
  "payload":{"day":"2026-03-02","note":"Slept well"},"updated_at":"2026-03-02T07:10:00Z"}],
 "next_after":43,"has_more":false}
```

Records come by `revision`, deleted ones included. Keep `next_after` and pass it as `after` the next
time; leave `after` out the first time. Read on while `has_more` is true: a page ends at `limit`
(100 by default, at most 1000), or earlier when its documents are large. A revision is listed only
once every lower one is, so a device that follows `next_after` misses nothing, also while another
device writes.

A deleted record is listed for 90 days. A device that was away for longer, and missed a deletion, gets
a **410**. It then reads the collection from its start with `resync=true` on every page, and once the
last page is in drops the records it holds that were not listed.

## Storage and deletion

- The document is [sealed](security-model.md#health-data-vault) under the user's own key, like every
  health value. The collection name, the id, the revision, the deleted flag and the time stay in
  clear: do not put anything about the user in a collection name.
- Documents are never logged and never quoted in an error. No webhook is sent for them.
- They are in the user's [archive](exports.md), in `canonical/app-records.ndjson`.
- They are deleted with the user. Erasing one provider's data leaves them, and so does
  `OHS_RETENTION_DAYS`: they are the user's own entries.
