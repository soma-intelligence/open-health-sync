-- SPDX-License-Identifier: AGPL-3.0-only
--
-- Codes of the Health Connect quantity types declared in internal/model with the
-- biomarkers work: cadence, power and speed records that do not name a sport, and the
-- elevation gained. None has a LOINC or SNOMED code that matches the measure exactly,
-- so both stay null. Each row stores the unit internal/model declares for the type.
INSERT INTO ohs_data.quantity_codes
    (canonical_code, loinc_code, snomed_code, ucum_unit, storage_unit, value_type, hot_table, promoted)
VALUES
    ('step_cadence', NULL, NULL, '/min', 'count/min', 'num', 'ohs_data.quantity_samples', true),
    ('exercise_power', NULL, NULL, 'W', 'W', 'num', 'ohs_data.quantity_samples', true),
    ('exercise_speed', NULL, NULL, 'm/s', 'm/s', 'num', 'ohs_data.quantity_samples', true),
    ('elevation_gain', NULL, NULL, 'm', 'm', 'num', 'ohs_data.quantity_samples', true)
ON CONFLICT (canonical_code) DO UPDATE SET
    loinc_code   = EXCLUDED.loinc_code,
    ucum_unit    = EXCLUDED.ucum_unit,
    storage_unit = EXCLUDED.storage_unit,
    value_type   = EXCLUDED.value_type,
    hot_table    = EXCLUDED.hot_table,
    promoted     = EXCLUDED.promoted,
    updated_at   = now();
