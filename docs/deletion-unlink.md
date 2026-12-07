# Deleting a person: unlink by default, erase on request

`DELETE /v1/users/{id}` has two modes. `unlink`, the default, deletes the person and keeps their
health data without them. `erase` (`?mode=erase`) deletes the data too. This note says what each
one does, why unlink re-seals the data instead of shredding it, and what unlinked data still is
under GDPR and HIPAA.

## What the API does

| | `mode=unlink` (default) | `mode=erase` |
|---|---|---|
| Answer | `202 {"job_id": "...", "mode": "unlink"}` | `202 {"job_id": "...", "mode": "erase"}` |
| At once | The user's status becomes `deleting`: reads are 404, tokens stop working, uploads get 401 | Same |
| User row, `external_ref`, time zone | Deleted | Deleted |
| Tokens, stored idempotent responses | Deleted | Deleted |
| Provider connections | Revoked at the provider (best effort), then deleted | Same |
| Consents, uploads, imports, sync jobs, sync log, share links | Deleted | Deleted |
| Time tags, rejected records, deletion tombstones, device aliases | Deleted (they can name the person or their accounts) | Deleted |
| Health records (`ohs_data`), coverage summary | Moved to a new random subject id, sealed again under the subject's keys | Deleted |
| Raw provider payloads | Moved to `raw/<tenant>/<subject>/`, sealed again to the subject's key | Deleted |
| The user's vault keys | Destroyed once the move is done | Destroyed first |
| Webhook | `user.deleted` with `data.mode: "unlink"` | `user.deleted` with `data.mode: "erase"` |
| Audit log | `user.erased`, user id, job id, `mode`, counts moved; never the subject id | `user.erased`, user id, job id, `mode` |
| `GET /v1/deletions/{job_id}` | `"mode": "unlink"` | `"mode": "erase"` |

Asking again while the job is unfinished returns the same job in the mode it was queued with. Any
other `mode` is a 400.

After an unlink the data answers to nothing on the API: the subject id is never returned, the
subject is not listed, and every route takes active users only. It stays in the database for the
operator: aggregate analysis, research under the operator's own legal basis, model training. The
pipeline summary still counts its records under `data.records`.

## How the move works

1. The worker locks the user row, so an ETL job still writing for the person finishes first, and
   draws a random subject id (UUIDv4). It creates a user row for it with status `unlinked`, no
   `external_ref`, no time zone, `created_at` at the start of the day (not the instant), and the
   person's `synthetic` flag.
2. It creates the subject's vault keys: a new data key and new KEM keys, wrapped by the tenant key
   like any user key. The index key is the person's (see below).
3. Each sealed row is opened under the person's keys and sealed again under the subject's: a
   sealed row binds its user id in its AAD, so it cannot change owner without being re-sealed. Rows
   stored clear (an instance not sealed yet) move with a plain update. A row that does not open
   (sealed under a key version already gone) is deleted.
4. Each raw object is opened under the person's keys and sealed again to the subject's public key,
   written under the subject's prefix, its row pointed at it, then the old object deleted. Raw keys
   stored in clear columns (`ecg_recordings.voltage_path`) are rewritten.
5. The erase then runs as for `mode=erase` on whatever is still under the person's id, starting
   with their keys.

The job keeps the subject id in `deletion_jobs.subject_id` while it runs, so a retry after a crash
moves into the same subject. That column is set to NULL in the transaction that finishes the job:
from then on no table holds the pair.

## Re-seal, not crypto-shred

The data sealed with the person's key is re-sealed under a key that belongs to the subject before
the person's key is destroyed. Crypto-shredding (destroying the key and leaving the ciphertext)
would make the kept data unreadable, which defeats keeping it. So:

- What the worker can open is re-sealed and kept.
- What it cannot open (no keys, a key version already gone, a raw object it cannot read) is
  crypto-shredded: it is left under the person's id and erased with their keys, as on an erase.
- `mode=erase` crypto-shreds everything first, then deletes it.

The subject's key is a platform key in the sense that matters: it is held by the instance under
the tenant key, and no one outside can ask for it by the person's identity.

The index key is carried over, as `ohs vault rotate user` does. The dedup hashes, source keys and
content MACs of the rows are HMACs under it, computed from record content the worker does not
have at hand. A fresh index key would mean recomputing every one of them from the opened values.
Keeping it costs this: a copy of the database taken before the deletion holds rows with the same
keyed hashes as the subject's.

## Re-identification risk

Unlinked data is pseudonymous, not anonymous. Under GDPR (Recital 26, Article 4(5)) data that can
be attributed to a person with additional information is still personal data, and so is data a
motivated party could single out. Under HIPAA, a random subject id is not de-identification: the
Safe Harbor method (45 CFR 164.514(b)(2)) removes 18 identifiers, among them every date more
precise than the year and device identifiers, and the records keep exact timestamps. Ways back to
the person that remain after an unlink:

- **Backups and replicas.** A backup from before the deletion holds the person's row, their rows
  and the same timestamps, values and keyed hashes: matching them names the subject. Expire
  backups, or rotate the root key and destroy the previous version, as for an erasure.
- **Raw payloads.** Provider payloads keep what the provider sent: account ids, sometimes a birth
  date, sex, height and weight, device serial numbers. Apple Health exports carry the person's
  characteristics.
- **Provider record ids.** `external_id` columns stay in clear; the provider can map them to the
  account.
- **The data itself.** Precise timestamps, GPS routes of workouts (a route starting at a home
  address), rare conditions, ECG traces and sleep and step patterns are quasi-identifiers. A
  route alone often names a person.
- **Timing.** The subject appears on the day the person's deletion is recorded in the audit log.
  The day granularity of `created_at` helps on a busy tenant, not on a quiet one. Raw object
  `created_at` and record `ingested_at` stay as they were.
- **Logs and webhooks already delivered.** What your own systems stored before the deletion
  (webhook payloads with `user_id`, exports) can be joined on timestamps.

## What would make it anonymous

None of this is built. Each item lowers the risk; together they approach anonymisation as GDPR
means it, which also needs an assessment of the dataset as a whole:

- Delete the raw payloads instead of moving them, and keep only the canonical records.
- Drop `external_id`, device ids, source names and bundle ids, and GPS routes.
- Generalize time: shift every timestamp of a subject by one random offset, or keep only dates or
  weeks, and drop `ingested_at`.
- Aggregate: keep daily or hourly summaries instead of samples.
- Give the subject a fresh index key and recompute the keyed hashes, so old copies cannot be
  joined on them.
- Check k-anonymity (or a stronger measure) of the kept set before releasing it, and suppress
  subjects who stand out.
- Under HIPAA, apply Safe Harbor or get an expert determination (45 CFR 164.514(b)(1)).

Until then, treat unlinked data as personal (and, under HIPAA, protected) data: keep it sealed,
limit who can read it, and name it in your records of processing. Use `mode=erase` when the person
asks for their data to be erased, or when you have no legal basis to keep it.
