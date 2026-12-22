-- SPDX-License-Identifier: AGPL-3.0-only
--
-- Codes of the device scores declared in internal/model with the biomarkers work: the
-- Garmin and Xiaomi stress levels, Garmin Body Battery, the three Ultrahuman scores and
-- Oura's breathing disturbance index. Each is a vendor's own figure with no LOINC or
-- SNOMED code, so both stay null. Each row stores the unit internal/model declares for
-- the type.
INSERT INTO ohs_data.quantity_codes
    (canonical_code, loinc_code, snomed_code, ucum_unit, storage_unit, value_type, hot_table, promoted)
VALUES
    ('garmin_stress_level', NULL, NULL, '{score}', 'score', 'num', 'ohs_data.quantity_samples', true),
    ('garmin_body_battery', NULL, NULL, '{score}', 'score', 'num', 'ohs_data.quantity_samples', true),
    ('xiaomi_stress_level', NULL, NULL, '{score}', 'score', 'num', 'ohs_data.quantity_samples', true),
    ('ultrahuman_recovery_index', NULL, NULL, '{score}', 'score', 'num', 'ohs_data.quantity_samples', true),
    ('ultrahuman_movement_index', NULL, NULL, '{score}', 'score', 'num', 'ohs_data.quantity_samples', true),
    ('ultrahuman_metabolic_score', NULL, NULL, '{score}', 'score', 'num', 'ohs_data.quantity_samples', true),
    ('breathing_disturbance_index', NULL, NULL, '/h', 'count/h', 'num', 'ohs_data.quantity_samples', true)
ON CONFLICT (canonical_code) DO UPDATE SET
    loinc_code   = EXCLUDED.loinc_code,
    ucum_unit    = EXCLUDED.ucum_unit,
    storage_unit = EXCLUDED.storage_unit,
    value_type   = EXCLUDED.value_type,
    hot_table    = EXCLUDED.hot_table,
    promoted     = EXCLUDED.promoted,
    updated_at   = now();
