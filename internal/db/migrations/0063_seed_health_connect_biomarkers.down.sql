-- SPDX-License-Identifier: AGPL-3.0-only
DELETE FROM ohs_data.quantity_codes WHERE canonical_code IN (
    'step_cadence',
    'exercise_power',
    'exercise_speed',
    'elevation_gain'
);
