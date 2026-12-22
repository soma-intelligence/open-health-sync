-- SPDX-License-Identifier: AGPL-3.0-only
DELETE FROM ohs_data.quantity_codes WHERE canonical_code IN (
    'garmin_stress_level',
    'garmin_body_battery',
    'xiaomi_stress_level',
    'ultrahuman_recovery_index',
    'ultrahuman_movement_index',
    'ultrahuman_metabolic_score',
    'breathing_disturbance_index'
);
