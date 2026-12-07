# Import an Apple Health export from a browser or an app

To import a Health app `export.zip` without the `ohs` command, upload the file to the server in
chunks and let the server import it: `POST /v1/users/{id}/uploads` opens the upload, each
`PUT /v1/uploads/{upload_id}` sends one chunk, `POST /v1/uploads/{upload_id}/complete` checks the
SHA-256 and queues the import, and `GET /v1/imports/{import_id}` tells you when it is done. An
interrupted upload resumes from the offset `HEAD /v1/uploads/{upload_id}` returns, so a 3 GB
export over a weak connection never starts again from zero.

The server converts the export exactly as [`ohs import apple-health`](../connectors/apple-health.md#importing-a-health-app-export)
does, with the default options, and stores it through the same encrypted path as any upload.
Importing the same export again, from a browser or from the command line, stores nothing twice.

## 1. Get a credential

Use a tenant API key (key scope `data:write`, and `data:read` to read the import), or a user
token with the `upload` scope. A user token works only for its own user, so a web or mobile app
can hand one to the person and let them upload their own export. Apple Health must be allowed
for the tenant.

## 2. Open the upload

Compute the SHA-256 of the file first (in a browser, `crypto.subtle.digest` over the file, or a
streaming hash for a large one).

```sh
SIZE=$(stat -f%z export.zip 2>/dev/null || stat -c%s export.zip)
SHA=$(shasum -a 256 export.zip | cut -d' ' -f1)
curl -s -X POST "$OHS_URL/v1/users/$OHS_USER/uploads" \
  -H "Authorization: Bearer $OHS_TOKEN" -H "Content-Type: application/json" \
  -d "{\"source\":\"apple_health_export\",\"size\":$SIZE,\"sha256\":\"$SHA\"}"
# 201 {"upload_id":"...","chunk_size":8388608,"received_bytes":0,"status":"open","expires_at":"...", ...}
```

`source` is `apple_health_export` for a Health app export (a bare `export.xml` works too). Other
files (Google Takeout, Health Connect, Samsung Health and Garmin exports, FIT, GPX, TCX, CSV and
JSON files) go through the same routes with a `format`: see
[import a health export file](import-health-export-files.md). `size` is in bytes and at most
`OHS_UPLOAD_MAX_MIB` ([self-hosting](../self-hosting.md)). `sha256` is 64 lower case hex
characters. The route takes an `Idempotency-Key`, so a retried create returns the same upload.

A user has one upload or import in progress at a time: a second create answers 409 until the
first is completed and imported, cancelled or expired.

## 3. Send the chunks

Send the file in order, one `PUT` per chunk of `chunk_size` bytes (the last one holds the rest).
`Content-Range` names the bytes, as `bytes <first>-<last>/<size>`:

```sh
CHUNK=8388608
OFFSET=0
while [ "$OFFSET" -lt "$SIZE" ]; do
  LAST=$(( OFFSET + CHUNK - 1 )); [ "$LAST" -ge "$SIZE" ] && LAST=$(( SIZE - 1 ))
  tail -c +$(( OFFSET + 1 )) export.zip | head -c $(( LAST - OFFSET + 1 )) |
    curl -sf -X PUT "$OHS_URL/v1/uploads/$UPLOAD_ID" -H "Authorization: Bearer $OHS_TOKEN" \
      -H "Content-Type: application/octet-stream" -H "Content-Range: bytes $OFFSET-$LAST/$SIZE" \
      --data-binary @- > /dev/null || break
  OFFSET=$(( LAST + 1 ))
done
```

Each answer is 200 with the upload and the header `Upload-Offset`, where the next chunk starts.
Sending a chunk the server already holds, with the same bytes, answers 200 again and changes
nothing; with other bytes it is a 409. A chunk that starts past `Upload-Offset` is a 409 whose
`Upload-Offset` header says where to go on from.

## 4. Resume after a cut

If a connection drops, nothing of the chunk in flight is kept. Ask where the upload stands and go
on from there:

```sh
curl -sI "$OHS_URL/v1/uploads/$UPLOAD_ID" -H "Authorization: Bearer $OHS_TOKEN" | grep -i upload-
# Upload-Offset: 16777216
# Upload-Length: 2931045112
```

`GET` on the same path returns the upload as JSON too. An upload with no new chunk for
`OHS_UPLOAD_EXPIRY_HOURS` (24 by default) expires: its chunks are deleted and it answers 410.

## 5. Complete and follow the import

```sh
curl -s -X POST "$OHS_URL/v1/uploads/$UPLOAD_ID/complete" -H "Authorization: Bearer $OHS_TOKEN"
# 202 {"import_id":"...","state":"queued","progress":0, ...}
curl -s "$OHS_URL/v1/imports/$IMPORT_ID" -H "Authorization: Bearer $OHS_TOKEN"
```

The server hashes what it received and compares it with the declared `sha256`. A mismatch
answers 422 and closes the upload: start a new one. Completing again returns the same import.

`state` goes `queued`, `running`, then `done` or `failed`. `progress` runs from 0 to 1 as
`export.xml` is read. `counts` gives the lines stored per HealthKit type, `skipped` the records
of types the server does not keep, and `invalid` the records that could not be read.
`parts_duplicate` counts the parts already stored by an earlier import of the same export.

When `state` is `failed`, `error_code` says why and `error` says it in words a person can read:

| `error_code` | What to do |
|---|---|
| `not_a_zip` | The file is not a zip: upload the `export.zip` the Health app made |
| `no_export_xml` | The zip holds no `export.xml`: export again with *Export All Health Data* |
| `unreadable_export` | The export is damaged: export again and upload the new file |
| `provider_off` | Apple Health is turned off for the tenant |
| `user_deleted` | The user was deleted during the import |
| `provider_erasing` | The user's Apple Health data is being erased: import again once it is done |
| `batch_conflict` | Part of this export was already stored with other content: export again |
| `cancelled` | The upload was cancelled |
| `internal_error` | The server failed after 3 tries: try again later; what was stored is kept |

The chunks are deleted once the import ends, whatever its result.

## 6. Cancel

```sh
curl -s -X DELETE "$OHS_URL/v1/uploads/$UPLOAD_ID" -H "Authorization: Bearer $OHS_TOKEN"
# 204
```

Cancelling stops an open upload, or the import of a completed one, and deletes the chunks. The
parts an import already stored stay. Cancelling an upload whose import has finished is a 409.

## Errors

Every error is an RFC 9457 problem (`application/problem+json`) with a `detail` in plain words.

| Status | When |
|---|---|
| 400 | Invalid body, `source`, `size` or `sha256`; `Content-Range` missing, not aligned on `chunk_size`, or naming another size; a body shorter than `Content-Range` says |
| 401 | Missing or invalid credential |
| 403 | The credential may not call the route, or Apple Health is off for the tenant |
| 404 | The user, upload or import does not exist or is not the caller's |
| 409 | Another upload or import in progress for the user; a chunk past `Upload-Offset`; a range already received with other bytes; completing before every byte arrived; cancelling a finished import |
| 410 | The upload was cancelled, expired or rejected for a bad hash: start a new one |
| 413 | The declared size is over the limit, or a body longer than `Content-Range` says |
| 422 | The bytes received do not match the declared `sha256` |
| 503 | Storage is full or not writable (with `Retry-After`) |

## How it is stored

Each chunk is sealed with the user's key, like every raw file, and kept in the raw store
(filesystem or S3) under `uploads/`, apart from the raw files the ETL reads. The import reads the
zip straight out of the chunks, a few at a time, so the server never holds the whole file in
memory, and writes the same parts `ohs import apple-health` would upload. Erasing the user erases
their chunks too. The full contract is in [`api/openapi.yaml`](../../api/openapi.yaml).
