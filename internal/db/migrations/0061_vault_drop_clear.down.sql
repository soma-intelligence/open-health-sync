-- SPDX-License-Identifier: AGPL-3.0-only
--
-- Back to release N: the clear value columns come back, empty (every row
-- keeps its values in its sealed column, which release N reads first).
-- The continuous aggregate ohs_data.quantity_hourly does not: its hours
-- would sum the clear columns, which are NULL now. Release N reads the
-- sealed hourly table, and the samples where it has no bucket, without it.

ALTER TABLE ohs_core.end_users ADD COLUMN metadata jsonb NOT NULL DEFAULT '{}'::jsonb;

ALTER TABLE ohs_data.quantity_samples  ALTER COLUMN sealed DROP NOT NULL;
ALTER TABLE ohs_data.category_samples  ALTER COLUMN sealed DROP NOT NULL;
ALTER TABLE ohs_data.heartbeat_samples ALTER COLUMN sealed DROP NOT NULL;
ALTER TABLE ohs_data.ecg_recordings    ALTER COLUMN sealed DROP NOT NULL;
ALTER TABLE ohs_data.ecg_samples       ALTER COLUMN sealed DROP NOT NULL;
ALTER TABLE ohs_data.sleep_sessions    ALTER COLUMN sealed DROP NOT NULL;
ALTER TABLE ohs_data.sleep_phases      ALTER COLUMN sealed DROP NOT NULL;
ALTER TABLE ohs_data.workouts          ALTER COLUMN sealed DROP NOT NULL;
ALTER TABLE ohs_data.workout_tracks    ALTER COLUMN sealed DROP NOT NULL;
ALTER TABLE ohs_data.route_points      ALTER COLUMN sealed DROP NOT NULL;
ALTER TABLE ohs_data.nutrition_logs    ALTER COLUMN sealed DROP NOT NULL;
ALTER TABLE ohs_data.observations      ALTER COLUMN sealed DROP NOT NULL;
ALTER TABLE ohs_data.daily_summaries   ALTER COLUMN sealed DROP NOT NULL;
ALTER TABLE ohs_data.time_tags         ALTER COLUMN sealed DROP NOT NULL;
ALTER TABLE ohs_data.series_blobs      ALTER COLUMN sealed DROP NOT NULL;
ALTER TABLE ohs_data.failed_records    ALTER COLUMN sealed DROP NOT NULL;

ALTER TABLE ohs_data.failed_records
    ADD COLUMN raw_payload jsonb,
    ADD COLUMN error_message text;
ALTER TABLE ohs_data.series_blobs ADD COLUMN points bytea;
ALTER TABLE ohs_data.series_blobs ALTER COLUMN points SET STORAGE EXTERNAL;
ALTER TABLE ohs_data.series_blobs
    ADD CONSTRAINT series_blobs_one_form CHECK ((points IS NULL) <> (sealed IS NULL));
ALTER TABLE ohs_data.time_tags
    ADD COLUMN kind text,
    ADD COLUMN label text,
    ADD COLUMN timezone text,
    ADD COLUMN note text,
    ADD COLUMN source text DEFAULT 'user';
ALTER TABLE ohs_data.time_tags
    ADD CONSTRAINT time_tags_kind_check CHECK (kind IN
        ('illness', 'injury', 'travel', 'jet_lag', 'vaccination', 'medication', 'alcohol', 'other')),
    ADD CONSTRAINT time_tags_label_check CHECK (char_length(label) BETWEEN 1 AND 100),
    ADD CONSTRAINT time_tags_timezone_check CHECK (char_length(timezone) BETWEEN 1 AND 64),
    ADD CONSTRAINT time_tags_note_check CHECK (char_length(note) BETWEEN 1 AND 2000),
    ADD CONSTRAINT time_tags_source_check CHECK (char_length(source) BETWEEN 1 AND 64);
ALTER TABLE ohs_data.daily_summaries
    ADD COLUMN readiness_score double precision,
    ADD COLUMN activity_score double precision,
    ADD COLUMN sleep_score double precision,
    ADD COLUMN recovery_score double precision,
    ADD COLUMN strain_score double precision,
    ADD COLUMN step_count integer,
    ADD COLUMN active_kcal double precision,
    ADD COLUMN total_kcal double precision,
    ADD COLUMN distance_m double precision,
    ADD COLUMN floors_climbed integer,
    ADD COLUMN resting_hr double precision,
    ADD COLUMN hrv_avg_ms double precision,
    ADD COLUMN metadata jsonb DEFAULT '{}'::jsonb;
ALTER TABLE ohs_data.observations
    ADD COLUMN value_num double precision,
    ADD COLUMN value_code text,
    ADD COLUMN value_text text,
    ADD COLUMN value_canonical double precision,
    ADD COLUMN type_concept text,
    ADD COLUMN source_value text,
    ADD COLUMN raw_ref text,
    ADD COLUMN source_name text,
    ADD COLUMN device_id text,
    ADD COLUMN metadata jsonb DEFAULT '{}'::jsonb;
ALTER TABLE ohs_data.nutrition_logs
    ADD COLUMN meal_type text,
    ADD COLUMN energy_kcal double precision,
    ADD COLUMN protein_g double precision,
    ADD COLUMN carbs_g double precision,
    ADD COLUMN fat_g double precision,
    ADD COLUMN fiber_g double precision,
    ADD COLUMN sugar_g double precision,
    ADD COLUMN sodium_mg double precision,
    ADD COLUMN nutrients_json jsonb,
    ADD COLUMN device_id text,
    ADD COLUMN metadata jsonb DEFAULT '{}'::jsonb;
ALTER TABLE ohs_data.route_points
    ADD COLUMN latitude double precision,
    ADD COLUMN longitude double precision,
    ADD COLUMN altitude_m double precision,
    ADD COLUMN speed_mps double precision,
    ADD COLUMN course_deg double precision;
ALTER TABLE ohs_data.workout_tracks
    ADD COLUMN length_m double precision,
    ADD COLUMN point_count integer;
ALTER TABLE ohs_data.workouts
    ADD COLUMN duration_s integer,
    ADD COLUMN active_energy_kcal double precision,
    ADD COLUMN distance_m double precision,
    ADD COLUMN avg_heart_rate double precision,
    ADD COLUMN max_heart_rate double precision,
    ADD COLUMN avg_speed_mps double precision,
    ADD COLUMN elevation_gain_m double precision,
    ADD COLUMN vo2_max double precision,
    ADD COLUMN device_id text,
    ADD COLUMN metadata jsonb DEFAULT '{}'::jsonb;
ALTER TABLE ohs_data.sleep_phases
    ADD COLUMN phase text,
    ADD COLUMN duration_s integer;
ALTER TABLE ohs_data.sleep_sessions
    ADD COLUMN total_sleep_seconds integer,
    ADD COLUMN deep_sleep_seconds integer,
    ADD COLUMN rem_sleep_seconds integer,
    ADD COLUMN light_sleep_seconds integer,
    ADD COLUMN awake_seconds integer,
    ADD COLUMN sleep_score double precision,
    ADD COLUMN hrv_avg_ms double precision,
    ADD COLUMN resting_hr double precision,
    ADD COLUMN respiratory_rate double precision,
    ADD COLUMN spo2_avg double precision,
    ADD COLUMN device_id text,
    ADD COLUMN metadata jsonb DEFAULT '{}'::jsonb;
ALTER TABLE ohs_data.ecg_samples
    ADD COLUMN time_since_sample_start double precision,
    ADD COLUMN voltage_uv double precision;
ALTER TABLE ohs_data.ecg_recordings
    ADD COLUMN classification integer,
    ADD COLUMN symptoms_status integer,
    ADD COLUMN average_heart_rate double precision,
    ADD COLUMN sampling_frequency double precision,
    ADD COLUMN number_of_measurements integer,
    ADD COLUMN device_id text,
    ADD COLUMN metadata jsonb DEFAULT '{}'::jsonb;
ALTER TABLE ohs_data.heartbeat_samples ADD COLUMN rr_ms double precision;
ALTER TABLE ohs_data.category_samples
    ADD COLUMN value_int integer,
    ADD COLUMN value_label text,
    ADD COLUMN source_name text,
    ADD COLUMN device_id text,
    ADD COLUMN metadata jsonb DEFAULT '{}'::jsonb;
ALTER TABLE ohs_data.quantity_samples
    ADD COLUMN value double precision,
    ADD COLUMN source_name text,
    ADD COLUMN source_bundle_id text,
    ADD COLUMN device_id text,
    ADD COLUMN device_model text,
    ADD COLUMN product_type text,
    ADD COLUMN was_user_entered boolean,
    ADD COLUMN metadata jsonb DEFAULT '{}'::jsonb;
