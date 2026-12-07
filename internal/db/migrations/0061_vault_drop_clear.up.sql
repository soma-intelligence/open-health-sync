-- SPDX-License-Identifier: AGPL-3.0-only
--
-- Health data vault, release N+1 (docs/specs/vault.md, "Migration of existing
-- instances", step 3): the clear value columns go. Since 0050 every row is
-- written with them NULL and its values in its sealed column, and `ohs vault
-- seal` converts what was stored before; once nothing is left in clear the
-- columns only invite a write in clear, so they are dropped. So is the
-- continuous aggregate ohs_data.quantity_hourly, whose materialized hours
-- hold clear sums, minimums and maximums: the statistics read the sealed
-- hourly table, which replaced it in 0050. And end_users.metadata, which no
-- release wrote and no API accepts.
--
-- DROP COLUMN only marks a column dropped: the bytes stay in the table files
-- until a rewrite. `ohs vault compact` (VACUUM FULL per table and chunk) is
-- that rewrite; the docs put it after this migration.
--
-- The guard: nothing may be left that `ohs vault status` reports, since the
-- columns below are where it would be. `ohs migrate up` runs this same block
-- before it starts, so a refusal there leaves the schema as it was; a
-- migration tool that skips that check stops here, in this transaction,
-- and marks the version dirty (`ohs migrate force <previous version> --yes`
-- clears it).
DO $guard$
DECLARE
    t       text;
    n       bigint;
    total   bigint := 0;
    detail  text := '';
BEGIN
    FOREACH t IN ARRAY ARRAY['category_samples', 'daily_summaries', 'ecg_recordings', 'failed_records',
        'nutrition_logs', 'observations', 'quantity_samples', 'series_blobs', 'sleep_phases',
        'sleep_sessions', 'time_tags', 'workout_tracks', 'workouts'] LOOP
        EXECUTE format('SELECT count(*) FROM ohs_data.%I WHERE sealed IS NULL', t) INTO n;
        IF n > 0 THEN
            total := total + n;
            detail := detail || format(' %s %s,', t, n);
        END IF;
    END LOOP;
    -- Per-point rows are left until the seal command moved them into their
    -- series blob, sealed or not.
    FOREACH t IN ARRAY ARRAY['ecg_samples', 'heartbeat_samples', 'route_points'] LOOP
        EXECUTE format('SELECT count(*) FROM ohs_data.%I', t) INTO n;
        IF n > 0 THEN
            total := total + n;
            detail := detail || format(' %s %s,', t, n);
        END IF;
    END LOOP;
    SELECT count(*) INTO n FROM ohs_sync.raw_objects r
    WHERE r.key !~ '/v[0-9]+\.[^/]*$'
      AND r.created_at < coalesce((SELECT min(k.created_at) FROM ohs_core.vault_keys k
          WHERE k.tenant_id = r.tenant_id AND k.user_id = r.user_id), 'infinity');
    IF n > 0 THEN
        total := total + n;
        detail := detail || format(' raw objects %s,', n);
    END IF;
    SELECT count(*) INTO n FROM ohs_sync.shares
    WHERE label <> '' AND left(label, 14) <> chr(1) || 'ohs.vault.v1:';
    IF n > 0 THEN
        total := total + n;
        detail := detail || format(' share labels %s,', n);
    END IF;
    SELECT count(*) INTO n FROM ohs_core.idempotency_keys
    WHERE status_code <> 0 AND length(response_body) > 0
      AND NOT (get_byte(response_body, 0) = 2 AND length(response_body) >= 45);
    IF n > 0 THEN
        total := total + n;
        detail := detail || format(' idempotent responses %s,', n);
    END IF;
    IF total > 0 THEN
        RAISE EXCEPTION 'vault: % rows are still stored clear (%): run `ohs vault seal` until `ohs vault status --check` passes, then migrate again',
            total, rtrim(ltrim(detail), ',')
            USING ERRCODE = 'check_violation';
    END IF;
    -- end_users.metadata is dropped below. No release ever wrote it, but a
    -- value put there by hand would be lost: refuse, and name it.
    SELECT count(*) INTO n FROM ohs_core.end_users WHERE metadata <> '{}'::jsonb;
    IF n > 0 THEN
        RAISE EXCEPTION 'vault: % users have a metadata value no release wrote; copy it out if you need it, then run UPDATE ohs_core.end_users SET metadata = ''{}'' and migrate again',
            n USING ERRCODE = 'check_violation';
    END IF;
END
$guard$;

-- The aggregate first: it reads the columns dropped below. Its refresh
-- policy goes with it.
DROP MATERIALIZED VIEW IF EXISTS ohs_data.quantity_hourly;

ALTER TABLE ohs_data.quantity_samples
    DROP COLUMN value,
    DROP COLUMN source_name,
    DROP COLUMN source_bundle_id,
    DROP COLUMN device_id,
    DROP COLUMN device_model,
    DROP COLUMN product_type,
    DROP COLUMN was_user_entered,
    DROP COLUMN metadata;
ALTER TABLE ohs_data.category_samples
    DROP COLUMN value_int,
    DROP COLUMN value_label,
    DROP COLUMN source_name,
    DROP COLUMN device_id,
    DROP COLUMN metadata;
ALTER TABLE ohs_data.heartbeat_samples DROP COLUMN rr_ms;
ALTER TABLE ohs_data.ecg_recordings
    DROP COLUMN classification,
    DROP COLUMN symptoms_status,
    DROP COLUMN average_heart_rate,
    DROP COLUMN sampling_frequency,
    DROP COLUMN number_of_measurements,
    DROP COLUMN device_id,
    DROP COLUMN metadata;
ALTER TABLE ohs_data.ecg_samples
    DROP COLUMN time_since_sample_start,
    DROP COLUMN voltage_uv;
ALTER TABLE ohs_data.sleep_sessions
    DROP COLUMN total_sleep_seconds,
    DROP COLUMN deep_sleep_seconds,
    DROP COLUMN rem_sleep_seconds,
    DROP COLUMN light_sleep_seconds,
    DROP COLUMN awake_seconds,
    DROP COLUMN sleep_score,
    DROP COLUMN hrv_avg_ms,
    DROP COLUMN resting_hr,
    DROP COLUMN respiratory_rate,
    DROP COLUMN spo2_avg,
    DROP COLUMN device_id,
    DROP COLUMN metadata;
ALTER TABLE ohs_data.sleep_phases
    DROP COLUMN phase,
    DROP COLUMN duration_s;
ALTER TABLE ohs_data.workouts
    DROP COLUMN duration_s,
    DROP COLUMN active_energy_kcal,
    DROP COLUMN distance_m,
    DROP COLUMN avg_heart_rate,
    DROP COLUMN max_heart_rate,
    DROP COLUMN avg_speed_mps,
    DROP COLUMN elevation_gain_m,
    DROP COLUMN vo2_max,
    DROP COLUMN device_id,
    DROP COLUMN metadata;
ALTER TABLE ohs_data.workout_tracks
    DROP COLUMN length_m,
    DROP COLUMN point_count;
ALTER TABLE ohs_data.route_points
    DROP COLUMN latitude,
    DROP COLUMN longitude,
    DROP COLUMN altitude_m,
    DROP COLUMN speed_mps,
    DROP COLUMN course_deg;
ALTER TABLE ohs_data.nutrition_logs
    DROP COLUMN meal_type,
    DROP COLUMN energy_kcal,
    DROP COLUMN protein_g,
    DROP COLUMN carbs_g,
    DROP COLUMN fat_g,
    DROP COLUMN fiber_g,
    DROP COLUMN sugar_g,
    DROP COLUMN sodium_mg,
    DROP COLUMN nutrients_json,
    DROP COLUMN device_id,
    DROP COLUMN metadata;
ALTER TABLE ohs_data.observations
    DROP COLUMN value_num,
    DROP COLUMN value_code,
    DROP COLUMN value_text,
    DROP COLUMN value_canonical,
    DROP COLUMN type_concept,
    DROP COLUMN source_value,
    DROP COLUMN raw_ref,
    DROP COLUMN source_name,
    DROP COLUMN device_id,
    DROP COLUMN metadata;
ALTER TABLE ohs_data.daily_summaries
    DROP COLUMN readiness_score,
    DROP COLUMN activity_score,
    DROP COLUMN sleep_score,
    DROP COLUMN recovery_score,
    DROP COLUMN strain_score,
    DROP COLUMN step_count,
    DROP COLUMN active_kcal,
    DROP COLUMN total_kcal,
    DROP COLUMN distance_m,
    DROP COLUMN floors_climbed,
    DROP COLUMN resting_hr,
    DROP COLUMN hrv_avg_ms,
    DROP COLUMN metadata;
ALTER TABLE ohs_data.time_tags
    DROP COLUMN kind,
    DROP COLUMN label,
    DROP COLUMN timezone,
    DROP COLUMN note,
    DROP COLUMN source;
ALTER TABLE ohs_data.series_blobs DROP COLUMN points;
ALTER TABLE ohs_data.failed_records
    DROP COLUMN raw_payload,
    DROP COLUMN error_message;

-- Every row is sealed from here on: a row without its sealed value would
-- be a row with no value at all, so the database refuses it.
ALTER TABLE ohs_data.quantity_samples ALTER COLUMN sealed SET NOT NULL;
ALTER TABLE ohs_data.category_samples ALTER COLUMN sealed SET NOT NULL;
ALTER TABLE ohs_data.heartbeat_samples ALTER COLUMN sealed SET NOT NULL;
ALTER TABLE ohs_data.ecg_recordings ALTER COLUMN sealed SET NOT NULL;
ALTER TABLE ohs_data.ecg_samples ALTER COLUMN sealed SET NOT NULL;
ALTER TABLE ohs_data.sleep_sessions ALTER COLUMN sealed SET NOT NULL;
ALTER TABLE ohs_data.sleep_phases ALTER COLUMN sealed SET NOT NULL;
ALTER TABLE ohs_data.workouts ALTER COLUMN sealed SET NOT NULL;
ALTER TABLE ohs_data.workout_tracks ALTER COLUMN sealed SET NOT NULL;
ALTER TABLE ohs_data.route_points ALTER COLUMN sealed SET NOT NULL;
ALTER TABLE ohs_data.nutrition_logs ALTER COLUMN sealed SET NOT NULL;
ALTER TABLE ohs_data.observations ALTER COLUMN sealed SET NOT NULL;
ALTER TABLE ohs_data.daily_summaries ALTER COLUMN sealed SET NOT NULL;
ALTER TABLE ohs_data.time_tags ALTER COLUMN sealed SET NOT NULL;
ALTER TABLE ohs_data.series_blobs ALTER COLUMN sealed SET NOT NULL;
ALTER TABLE ohs_data.failed_records ALTER COLUMN sealed SET NOT NULL;

ALTER TABLE ohs_core.end_users DROP COLUMN metadata;
