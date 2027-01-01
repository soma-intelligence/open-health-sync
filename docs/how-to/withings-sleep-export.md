# Export Withings sleep data to CSV or SQL

The Withings app shows your nights from a Sleep Analyzer mat or a ScanWatch, but its data export
gives you files once. Open Health Sync pulls your nights through the Withings API into a
PostgreSQL database you run, keeps them up to date as Withings notifies each new night, and
exports them as CSV or Parquet at any time: sleep stages, sleep score, heart rate, breathing
rate, snoring and breathing disturbances. Open Health Sync is open source and self-hosted.

## 1. Start an instance

You need Docker with Compose v2.24 or later, plus `curl`, `jq`, `openssl` and Go 1.26 or later.
From a clone of the repository:

```sh
git clone https://github.com/soma-intelligence/open-health-sync.git && cd open-health-sync
cp .env.example .env
sed -i.bak "s|^OHS_ENCRYPTION_KEY=.*|OHS_ENCRYPTION_KEY=$(openssl rand -base64 32)|" .env
docker compose --env-file .env -f deploy/docker-compose.yml up -d --wait
docker compose --env-file .env -f deploy/docker-compose.yml exec -T ohs \
  /ohs admin personal setup > ~/.ohs.env
chmod 600 ~/.ohs.env
set -a; . ~/.ohs.env; set +a
```

## 2. Connect your Withings account

Withings data reaches the API through a Withings developer application that you register
yourself:

1. In the Withings developer dashboard (`developer.withings.com`), create an application with
   the callback URL `<OHS_PUBLIC_URL>/oauth/withings/callback`
   ([details](../connectors/withings.md#1-get-your-keys)).
2. Add its keys to `.env` and restart:

   ```sh
   OHS_WITHINGS_CLIENT_ID=...
   OHS_WITHINGS_CLIENT_SECRET=...
   ```

3. Open Withings' consent page and allow access, sleep included:

   ```sh
   go run ./recipes/connect withings
   ```

The last 90 days arrive in the background, and each new night follows when Withings notifies
it, or with the regular pull. Check that the backfill is done when `pending_jobs` reaches 0:

```sh
curl -s "$OHS_URL/v1/users/$OHS_USER/coverage" -H "Authorization: Bearer $OHS_KEY" | jq .pending_jobs
```

## 3. Export to CSV or Parquet

Your nights, one row each:

```sh
curl -sOJ "$OHS_URL/v1/users/$OHS_USER/exports/sleep?format=csv" \
  -H "Authorization: Bearer $OHS_KEY"
```

| Column | Withings figure |
|---|---|
| `bedtime_start`, `bedtime_end` | the night, in UTC |
| `total_sleep_seconds` | deep + light + REM |
| `deep_sleep_seconds`, `light_sleep_seconds`, `rem_sleep_seconds`, `awake_seconds` | the stages |
| `sleep_score` | Withings' sleep score, 0 to 100 |
| `resting_hr` | the night's lowest heart rate (`hr_min`) |
| `respiratory_rate` | the average breathing rate (`rr_average`) |
| `metadata` | `hr_average` and `hr_max`, `sleep_efficiency`, `sleep_latency`, `wakeupcount`, `out_of_bed_count`, `snoring` (seconds) and `snoringepisodecount`, `breathing_disturbances_intensity`, `apnea_hypopnea_index`, and your time zone, when your device measures them |

The stage of each part of the night is in the sleep phases
(`GET /v1/users/{id}/sleep/{session_id}/phases`). `go run ./recipes/export-all` writes every
list at once, and `-format parquet` gives files for pandas, Polars or DuckDB. Columns and types
are described in [CSV and Parquet exports](../exports.md).

## 4. Query it with SQL

```sh
docker compose --env-file .env -f deploy/docker-compose.yml exec postgres \
  psql -U ohs -d ohs -v user="$OHS_USER"
```

Your last two weeks, with snoring:

```sql
SELECT bedtime_start::date AS night,
       round(total_sleep_seconds / 3600.0, 1) AS hours,
       deep_sleep_seconds / 60 AS deep_min, rem_sleep_seconds / 60 AS rem_min,
       sleep_score, resting_hr,
       round((metadata->>'snoring')::numeric / 60) AS snoring_min
FROM ohs_data.sleep_sessions
WHERE user_id = :'user' AND provider = 'withings'
ORDER BY bedtime_start DESC
LIMIT 14;
```

Breathing disturbances, month by month:

```sql
SELECT date_trunc('month', bedtime_start)::date AS month,
       count(*) AS nights,
       round(avg((metadata->>'breathing_disturbances_intensity')::numeric), 1) AS avg_disturbances,
       round(avg(respiratory_rate)::numeric, 1) AS avg_breaths_per_min
FROM ohs_data.sleep_sessions
WHERE user_id = :'user' AND provider = 'withings'
  AND metadata ? 'breathing_disturbances_intensity'
GROUP BY month
ORDER BY month DESC;
```

These figures are for your own records, not a diagnosis: talk to a doctor about your breathing
at night.

## Next

- [Export your weight and blood pressure](withings-export.md) from the same connection.
- Compare with your watch or ring: [merging several wearables](merge-multiple-wearables.md)
  explains how nights measured twice are handled.
- [Read your sleep](../learn/read-your-sleep.md), a longer project on the same data.
