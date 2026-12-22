-- SPDX-License-Identifier: AGPL-3.0-only
DROP TABLE ohs_core.hosted_gaps, ohs_core.hosted_counters, ohs_core.hosted_read_events;
ALTER TABLE ohs_core.api_keys DROP COLUMN hosted_external;
