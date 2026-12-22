-- SPDX-License-Identifier: AGPL-3.0-only
ALTER TABLE ohs_data.category_samples DROP COLUMN IF EXISTS content_mac;
ALTER TABLE ohs_data.category_samples DROP COLUMN IF EXISTS captured_at;
DELETE FROM ohs_data.quantity_codes WHERE canonical_code IN (
    'atrial_fibrillation_burden',
    'heart_rate_recovery_one_minute',
    'peripheral_perfusion_index',
    'apple_sleeping_breathing_disturbances',
    'apple_walking_steadiness',
    'walking_asymmetry_percentage',
    'walking_double_support_percentage',
    'walking_step_length',
    'six_minute_walk_test_distance',
    'stair_ascent_speed',
    'stair_descent_speed',
    'time_in_daylight',
    'cycling_cadence',
    'cycling_speed',
    'cycling_functional_threshold_power',
    'cross_country_skiing_speed',
    'paddle_sports_speed',
    'rowing_speed',
    'distance_cross_country_skiing',
    'distance_paddle_sports',
    'distance_rowing',
    'distance_skating_sports',
    'swimming_stroke_count',
    'workout_effort_score',
    'estimated_workout_effort_score'
);
