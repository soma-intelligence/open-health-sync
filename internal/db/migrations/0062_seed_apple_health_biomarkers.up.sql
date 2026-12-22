-- SPDX-License-Identifier: AGPL-3.0-only
--
-- Codes of the Apple Health quantity types declared in internal/model with the biomarkers
-- work: heart and respiratory readings, walking and gait measures, sport speeds and
-- distances, cadence, daylight and the workout effort scores. None has a LOINC or SNOMED
-- code that matches the measure exactly, so both stay null. Each row stores the unit
-- internal/model declares for the type.
INSERT INTO ohs_data.quantity_codes
    (canonical_code, loinc_code, snomed_code, ucum_unit, storage_unit, value_type, hot_table, promoted)
VALUES
    ('atrial_fibrillation_burden', NULL, NULL, '%', 'percent', 'num', 'ohs_data.quantity_samples', true),
    ('heart_rate_recovery_one_minute', NULL, NULL, '/min', 'bpm', 'num', 'ohs_data.quantity_samples', true),
    ('peripheral_perfusion_index', NULL, NULL, '%', 'percent', 'num', 'ohs_data.quantity_samples', true),
    ('apple_sleeping_breathing_disturbances', NULL, NULL, '{count}', 'count', 'num', 'ohs_data.quantity_samples', true),
    ('apple_walking_steadiness', NULL, NULL, '%', 'percent', 'num', 'ohs_data.quantity_samples', true),
    ('walking_asymmetry_percentage', NULL, NULL, '%', 'percent', 'num', 'ohs_data.quantity_samples', true),
    ('walking_double_support_percentage', NULL, NULL, '%', 'percent', 'num', 'ohs_data.quantity_samples', true),
    ('walking_step_length', NULL, NULL, 'm', 'm', 'num', 'ohs_data.quantity_samples', true),
    ('six_minute_walk_test_distance', NULL, NULL, 'm', 'm', 'num', 'ohs_data.quantity_samples', true),
    ('stair_ascent_speed', NULL, NULL, 'm/s', 'm/s', 'num', 'ohs_data.quantity_samples', true),
    ('stair_descent_speed', NULL, NULL, 'm/s', 'm/s', 'num', 'ohs_data.quantity_samples', true),
    ('time_in_daylight', NULL, NULL, 'min', 'min', 'num', 'ohs_data.quantity_samples', true),
    ('cycling_cadence', NULL, NULL, '/min', 'count/min', 'num', 'ohs_data.quantity_samples', true),
    ('cycling_speed', NULL, NULL, 'm/s', 'm/s', 'num', 'ohs_data.quantity_samples', true),
    ('cycling_functional_threshold_power', NULL, NULL, 'W', 'W', 'num', 'ohs_data.quantity_samples', true),
    ('cross_country_skiing_speed', NULL, NULL, 'm/s', 'm/s', 'num', 'ohs_data.quantity_samples', true),
    ('paddle_sports_speed', NULL, NULL, 'm/s', 'm/s', 'num', 'ohs_data.quantity_samples', true),
    ('rowing_speed', NULL, NULL, 'm/s', 'm/s', 'num', 'ohs_data.quantity_samples', true),
    ('distance_cross_country_skiing', NULL, NULL, 'm', 'm', 'num', 'ohs_data.quantity_samples', true),
    ('distance_paddle_sports', NULL, NULL, 'm', 'm', 'num', 'ohs_data.quantity_samples', true),
    ('distance_rowing', NULL, NULL, 'm', 'm', 'num', 'ohs_data.quantity_samples', true),
    ('distance_skating_sports', NULL, NULL, 'm', 'm', 'num', 'ohs_data.quantity_samples', true),
    ('swimming_stroke_count', NULL, NULL, '{count}', 'count', 'num', 'ohs_data.quantity_samples', true),
    ('workout_effort_score', NULL, NULL, '{score}', 'score', 'num', 'ohs_data.quantity_samples', true),
    ('estimated_workout_effort_score', NULL, NULL, '{score}', 'score', 'num', 'ohs_data.quantity_samples', true)
ON CONFLICT (canonical_code) DO UPDATE SET
    loinc_code   = EXCLUDED.loinc_code,
    ucum_unit    = EXCLUDED.ucum_unit,
    storage_unit = EXCLUDED.storage_unit,
    value_type   = EXCLUDED.value_type,
    hot_table    = EXCLUDED.hot_table,
    promoted     = EXCLUDED.promoted,
    updated_at   = now();

-- A pregnancy, lactation or contraceptive entry is stored while it runs and stored again once it
-- ends, so a category sample can now be replaced by a later copy of itself, as a quantity sample
-- is. captured_at orders the two copies (0045); content_mac tells an unchanged sealed row (0050).
-- NULL in every row written before, which carries no order and is replaced.
ALTER TABLE ohs_data.category_samples ADD COLUMN IF NOT EXISTS captured_at timestamptz;
ALTER TABLE ohs_data.category_samples ADD COLUMN IF NOT EXISTS content_mac bytea;
