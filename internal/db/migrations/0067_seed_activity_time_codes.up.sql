-- SPDX-License-Identifier: AGPL-3.0-only
--
-- Minutes a provider classed as light activity or as time without movement. No LOINC or SNOMED code
-- describes a vendor's class of a day, so both stay null.
INSERT INTO ohs_data.quantity_codes
    (canonical_code, loinc_code, snomed_code, ucum_unit, storage_unit, value_type, hot_table, promoted)
VALUES
    ('light_activity_time', NULL, NULL, 'min', 'min', 'num', 'ohs_data.quantity_samples', true),
    ('sedentary_time', NULL, NULL, 'min', 'min', 'num', 'ohs_data.quantity_samples', true)
ON CONFLICT (canonical_code) DO UPDATE SET
    ucum_unit    = EXCLUDED.ucum_unit,
    storage_unit = EXCLUDED.storage_unit,
    value_type   = EXCLUDED.value_type,
    hot_table    = EXCLUDED.hot_table,
    promoted     = EXCLUDED.promoted,
    updated_at   = now();
