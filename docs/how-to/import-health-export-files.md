# Import a health export file from a browser or an app

To import a file a person exported from a health app, upload it with the same resumable routes as
an Apple Health export ([import an Apple Health export from a browser](import-apple-health-export-from-a-browser.md))
and name its `format` when you open the upload, or leave `format` out and let the server
recognize the file once it has arrived. Every file is sealed with the user's key before it is read,
and importing the same file again stores nothing twice.

```sh
curl -s -X POST "$OHS_URL/v1/users/$OHS_USER/uploads" \
  -H "Authorization: Bearer $OHS_TOKEN" -H "Content-Type: application/json" \
  -d "{\"format\":\"samsung_health\",\"size\":$SIZE,\"sha256\":\"$SHA\"}"
```

## Formats

| `format` | File | Stored as |
|---|---|---|
| `apple_health` | the Health app's `export.zip`, or its `export.xml` alone (routes and ECGs need the zip) | `apple_health` |
| `google_takeout` | a Google Takeout zip with a `Fit` folder: `All Data` points (the merged stream of a type when Google wrote one), else `Daily activity metrics`, and the `Activities` files | `file_import`, `activity_files` |
| `health_connect` | a zip of NDJSON files, one Health Connect record per line, as `POST /v1/ingest/health-connect` takes them | `health_connect` |
| `samsung_health` | the Samsung Health export zip: heart rate, steps (the per interval table, else the daily trend), weight, body fat, height, SpO2, blood pressure, glucose, temperature, respiratory rate | `file_import` |
| `garmin` | a Garmin Connect export zip: every FIT, GPX and TCX file in it, nested archives one level deep | `activity_files`, `file_import` |
| `fit` | one FIT file: an activity, or a monitoring file (heart rate and steps) | `activity_files` or `file_import` |
| `gpx`, `tcx` | one activity | `activity_files` |
| `csv` | a header naming `timestamp`, `type`, `value` and optionally `unit`, `end_timestamp`, `source`; times in RFC 3339 with an offset, or Unix seconds or milliseconds | `file_import` |
| `json` | Open mHealth data points, or samples as `GET /v1/users/{id}/samples` serves them; an array, a `data` list, or one object per line | `file_import` |

A CSV or JSON `type` is a quantity type of the [data model](../data-model.md) (`heart_rate`,
`step_count`, `body_mass`...) or a common name (`steps`, `weight`, `spo2`, `glucose`); values are
converted to the storage unit (`lb` to `kg`, `F` to `celsius`). A type the server does not store
lands in the import's `skipped` counts, a row it cannot read in `invalid`.

The readings of these files are stored under the provider `file_import`; their `source_slug`
names where they came from (`samsung_health`, `google_fit`, `garmin`, `open_mhealth`,
`csv_import`, `json_import`, or the `source` column of a CSV row).

## Recognizing a file

With no `format`, the server looks at the bytes once the upload is complete: the entry names of a
zip (`export.xml`, `Takeout/Fit/`, `com.samsung.*.csv`, `health_connect_export.db` or NDJSON
records, `DI_CONNECT/` or FIT files), the root element of an XML file (`HealthData`, `gpx`,
`TrainingCenterDatabase`), the FIT header (`.FIT` at byte 8), a JSON document, or a CSV header
with `timestamp,type,value`. Anything else fails the import with `unknown_format`.

## Limits

An archive is checked from its directory before any entry is read: at most 200,000 entries,
64 GiB uncompressed in all, and no entry over 1 MiB compressed more than 200 to 1
(`archive_too_large`). An entry with an absolute path or a `..` segment refuses the whole archive
(`unsafe_path`). A file read whole (a CSV, a JSON file, an activity file, a nested archive) is at
most 256 MiB (`file_too_large`). XML entities a document declares are never expanded.

## Errors

A failed import has an `error_code` and a one line `error`:

| `error_code` | Meaning |
|---|---|
| `unknown_format` | Not a format the server reads |
| `format_mismatch` | The file is not the `format` named |
| `unreadable_file` | Damaged, or not laid out as its format expects |
| `archive_too_large` | More entries, bytes or compression than the server takes |
| `unsafe_path` | An entry of the archive has an unsafe path |
| `file_too_large` | A file inside the archive is over 256 MiB |
| `no_records` | Nothing in the file to import |
| `health_connect_database` | The Android Health Connect database export, not read yet: upload from the app with the SDK instead |

The Apple Health codes (`not_a_zip`, `no_export_xml`, ...) and the common ones (`provider_off`,
`user_deleted`, `cancelled`, `internal_error`) keep their meaning.
