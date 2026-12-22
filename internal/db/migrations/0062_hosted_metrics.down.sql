-- SPDX-License-Identifier: AGPL-3.0-only
DROP FUNCTION ohs_hosted.acknowledge(uuid[]);
DROP VIEW ohs_hosted.gaps, ohs_hosted.counters, ohs_hosted.events, ohs_hosted.state;
DROP SCHEMA ohs_hosted;
DROP TABLE ohs_core.hosted_gaps, ohs_core.hosted_runs, ohs_core.hosted_counters, ohs_core.hosted_events,
    ohs_core.hosted_live_syncs, ohs_core.hosted_live_sync_notes, ohs_core.hosted_live_sync_search;
ALTER TABLE ohs_sync.raw_objects DROP COLUMN imported;
