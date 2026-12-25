# Combine data from several wearables without counting it twice

Open Health Sync stores every source's records as received and, by default, reads them through a
merged view (`view=merged`): a record is listed only when no better ranked source has a matching
one, so a sum or an average counts nothing twice. You choose which source wins per metric with
`PUT /v1/users/{id}/source-priorities`, and `view=all` still gives you every record.

A ring and a watch both record the night, a phone and a watch both count steps, a sample arrives
directly and again through an aggregator. The merged view applies to `samples`,
`category-samples`, `sleep`, `workouts`, `daily`, the FHIR search and the exports.

## 1. Start an instance with overlapping sources

Follow the [quickstart](../../README.md#quickstart). `ohs seed --demo` writes 90 days from six
sources that overlap the way real devices do (an Oura ring and a WHOOP strap both record sleep,
for instance), so you can try everything below before connecting your own
([demo data](../demo.md)). With real accounts, connect each one (`go run ./recipes/connect oura`,
then `whoop`, and so on); see the [connectors](../connectors/README.md).

## 2. Read the merged view and compare it with every record

```sh
curl -s "$OHS_URL/v1/users/$OHS_USER/sleep?start=2026-10-01&end=2026-10-08" \
  -H "Authorization: Bearer $OHS_KEY"                  # one session per night
curl -s "$OHS_URL/v1/users/$OHS_USER/sleep?start=2026-10-01&end=2026-10-08&view=all" \
  -H "Authorization: Bearer $OHS_KEY"                  # every source's sessions
```

Two applications inside one provider are two sources as well. A watch and a sleep application that both
score a night in Apple Health make two sessions, each with its own stages, and so do two
applications of Health Connect. The merged view lists one of them, first the one a watch wrote. A time in
bed the phone wrote counts as the watch's when it holds the stages of the watch, and as the sleep application's
when it holds those. A time in bed that holds no sleep never stands in for a session that has some.

A session is left out when it shares at least half of the shorter one with a better ranked session. A piece
of a sleep application's night that sticks out of the watch's night, cut off by a gap of more than an hour, can
therefore be listed beside it, with the minutes that both recorded. The reverse holds too: a watch that stops
early, taken off or out of battery, hides an application's longer night when they share half of the watch's.
Two sources that a file names only by their device, without an application, can both be listed.

Every record carries `provider`, `source`, `device` and `ingested_at`, so you always know where a
value came from. Two records of one metric match when they are close in time:

| Kind | Example metrics | Match when |
|---|---|---|
| counts | `step_count`, `active_energy_burned`, distances | the intervals overlap (a day total overlaps the whole day) |
| readings | `heart_rate`, `oxygen_saturation`, `respiratory_rate`, blood pressure | within 5 minutes |
| nightly or daily figures | `resting_heart_rate`, `hrv_rmssd`, `hrv_sdnn`, scores | within 12 hours |
| body measurements | `body_mass`, `body_fat_percentage`, `body_temperature` | within an hour |
| sessions | sleep sessions, workouts | they share at least half of the shorter one (a nap beside the night stays) |
| anything else | | the intervals overlap |

## 3. Choose which source wins

```sh
curl -s -X PUT "$OHS_URL/v1/users/$OHS_USER/source-priorities" -H "Authorization: Bearer $OHS_KEY" \
  -H 'Content-Type: application/json' \
  -d '{"priorities": {"sleep": ["oura", "whoop"], "step_count": ["apple_health"]}}'
```

Keys are a metric (a quantity type, `sleep` or `workouts`), a group (`activity`, `heart`,
`recovery`, `body`, `sleep`, `workouts`) or `*` for every metric. The most specific order wins:
the metric, then its group, then `*`, then the built-in order of the group. A source missing from
an order ranks after every listed one. Within one source, a stream worn on the body (a watch, a ring, a band,
a chest strap) ranks before the others (a phone). The device type tells them apart when the source sends one,
as Health Connect does. Otherwise a name with "watch" in it is worn, and so is everything from Garmin, Oura,
Polar, Ultrahuman and WHOOP. Oura and WHOOP are known as worn when they are the record's own source. The
same data that reaches the server through Apple Health has the source `apple_health`, and only a name with
"watch" in it is worn there.

The built-in orders name every connector of a device or a service. A Health Connect application that they do not
name ranks last. They start with:

| Order | First sources |
|---|---|
| `activity` | `apple_health`, `polar`, `garmin`, `fitbit`, `samsung_health`, `withings` |
| `heart` | `apple_health`, `polar`, `garmin`, `whoop`, `oura`, `fitbit` |
| `recovery` | `oura`, `whoop`, `ultrahuman`, `polar`, `garmin`, `fitbit` |
| `body` | `withings`, `garmin`, `fitbit`, `xiaomi`, `samsung_health`, `zepp` |
| `sleep` | `oura`, `whoop`, `eight_sleep`, `withings`, `ultrahuman`, `polar` |
| `workouts` | `polar`, `garmin`, `coros`, `wahoo`, `suunto`, `zwift` |
| `*` | `apple_health`, `oura`, `whoop`, `polar`, `garmin`, `fitbit` |

`GET .../source-priorities` returns your `priorities` and the built-in `defaults`, in full;
`{"priorities": {}}` goes back to the defaults. Stored records never change, so you can set
the order at any time. The daily totals that the server adds up itself are written with the order, so
it writes that user's days again in the background: they follow within minutes, or longer for years
of dense records.

## 4. Read one figure per day

In the merged view `daily` holds one summary per local day. Each figure comes from the best ranked
source that has it, and `sources` names that source per figure:

```json
{"date": "2026-03-02", "step_count": 10000, "readiness_score": 80, "resting_hr": 50,
 "sources": {"step_count": "apple_health", "readiness_score": "oura", "resting_hr": "whoop"}, ...}
```

With `view=all`, `daily` holds one row per provider and day, and a second one when the server fills the
resting heart rate or the HRV that the provider's own summary lacks.

Steps, energy, distance and floors of a provider that sends no daily summary, such as Apple Health
or Health Connect, are added up by the server, record by record, as in `samples`: the watch, then the phone
where the watch has nothing. A morning with the watch and an evening with only the phone give one
day with both. Each record counts in the local day it was made in, also on a day of travel.
`metadata.totals` of that row names the sources behind each total and the share of each:

```json
{"date": "2026-03-02", "step_count": 9500, "metadata": {"derived": true, "timezone": "Europe/Paris",
 "totals": {"step_count": {"value": 9500, "unknown": true, "records": 2, "min": 4000, "max": 5500, "sources": [
   {"source": "apple_health", "source_name": "iPhone", "share": 0.579},
   {"source": "apple_health", "source_name": "Apple Watch", "worn": true, "share": 0.421}]}}}, ...}
```

Two trackers of one provider that names no application, such as two Withings devices, are told apart
by their device id in `daily`: where both count the same hours, one of them counts. `samples` sees them as one source and
lists the records of both.

To check a step total, request `samples/stats?type=step_count&interval=day` for the same dates
and compare `sum` with `step_count` in `daily`. Leave out `tz` to use the user's time zone.
With a different `tz`, a date still uses `daily` if both boundaries match the user's zone.
Otherwise the server groups samples of the requested type by their start time in that zone.
A late walk can then count toward the next day.

## 5. Pick the order from your own data

The `compare-sources` recipe shows how far two devices are apart on the days both measured:

```sh
go run ./recipes/compare-sources                       # steps, last 14 days
go run ./recipes/compare-sources -metric sleep         # also resting_hr, hrv
go run ./recipes/compare-sources -metric resting_hr -days 30
```

It prints one column per provider, the typical gap and which one reads higher
([recipe](../recipes/compare-sources.md)).

## Where nothing is merged

- `samples/stats` with `view=all` returns one series per provider, source and unit. A phone and a
  watch that both count steps stay two series: do not add them up. The default view is merged, and
  its days of steps in the user's own time zone are those of `/daily`.
- Nutrition logs and ECG recordings have no merge: two apps logging one meal are two entries.
- A full backup export should pass `view=all`:

  ```sh
  curl -sOJ "$OHS_URL/v1/users/$OHS_USER/exports/daily?format=csv&view=all" \
    -H "Authorization: Bearer $OHS_KEY"
  ```

## Related

- [API guide: the merged view](../api.md#several-sources-of-one-metric-the-merged-view)
- [Export WHOOP data to CSV or Parquet](whoop-export.md)
- [Export Withings weight and blood pressure](withings-export.md)
- [Share your health data with your clinician](share-with-clinician.md)
- [Get Oura data as FHIR R4](oura-fhir.md)
- [README](../../README.md)
