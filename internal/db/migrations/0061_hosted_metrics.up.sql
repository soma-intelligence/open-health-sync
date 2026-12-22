-- SPDX-License-Identifier: AGPL-3.0-only
--
-- Local counts of GET /v1/users/{id}/samples, and the first live sync of each project, for an
-- instance run as a hosted service (OHS_HOSTED_READ_METRICS, off by default; written by
-- internal/hostedmetrics). Nothing leaves the database, and no row names a key, an address or a
-- health value, nor a user, but for the notes of the etl processes (hosted_live_sync_notes). Every
-- api process adds what it saw every few seconds. Rows go after 7 days, but for the note that a
-- project has synced.

-- What happened to a project for the first time. api_read_succeeded: its first complete read on a
-- UTC day. first_live_sync: the first time a real source stored records for it, at most one ever
-- (hosted_live_syncs). event_id never changes. occurred_at may still move earlier until every
-- open run has flushed_through later than it. acknowledged_at is when a forwarder said that it
-- has the event.
CREATE TABLE ohs_core.hosted_events (
    event_id        uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id       uuid        NOT NULL REFERENCES ohs_core.tenants (id) ON DELETE CASCADE,
    kind            text        NOT NULL CHECK (kind IN ('api_read_succeeded', 'first_live_sync')),
    day             date        NOT NULL,
    occurred_at     timestamptz NOT NULL,
    acknowledged_at timestamptz,
    CHECK (day = (occurred_at AT TIME ZONE 'UTC')::date),
    UNIQUE (tenant_id, kind, day)
);

-- The projects that have synced, kept as long as they exist. synced_at is when their first live
-- sync succeeded, until the next flush of an api process puts it in hosted_events, then NULL. It
-- is NULL from the start for a project that had real data before collection started: it never has
-- the event.
CREATE TABLE ohs_core.hosted_live_syncs (
    tenant_id uuid        PRIMARY KEY REFERENCES ohs_core.tenants (id) ON DELETE CASCADE,
    synced_at timestamptz
);
CREATE INDEX hosted_live_syncs_waiting ON ohs_core.hosted_live_syncs (tenant_id) WHERE synced_at IS NOT NULL;

-- The raw objects of real sources that stored records for a project that has no row above yet: the
-- etl process writes one with the records. The etl processes turn them into that row a few seconds
-- later, those of a pull once the pull has succeeded, and delete them. The deletion worker removes
-- those of a deleted user. No key, unique index or constraint: the write of health data that adds a
-- row must not wait for another transaction.
CREATE TABLE ohs_core.hosted_live_sync_notes (
    tenant_id     uuid        NOT NULL,
    user_id       uuid        NOT NULL,
    raw_object_id bigint      NOT NULL,
    pull_job_id   bigint,
    stored_at     timestamptz NOT NULL
);
CREATE INDEX hosted_live_sync_notes_object ON ohs_core.hosted_live_sync_notes (tenant_id, raw_object_id);

-- One row, from the first etl process that notes live syncs. Real data stored before since is from
-- before collection. marked says that every project that had some is in hosted_live_syncs, and
-- everything stored before searched_through without a note was looked for.
CREATE TABLE ohs_core.hosted_live_sync_search (
    only_row         boolean     PRIMARY KEY DEFAULT true CHECK (only_row),
    since            timestamptz NOT NULL,
    marked           boolean     NOT NULL DEFAULT false,
    searched_through timestamptz NOT NULL
);

-- What `ohs import` sent, by its own word (X-OHS-Import): an operator who moves files in, not a
-- source that syncs.
ALTER TABLE ohs_sync.raw_objects ADD COLUMN imported boolean NOT NULL DEFAULT false;

-- Totals of a UTC day, which only grow. tenant_id is the nil UUID for a request whose caller
-- was not identified. It references nothing: the total of a day must not fall when a tenant
-- goes.
CREATE TABLE ohs_core.hosted_counters (
    day       date   NOT NULL,
    tenant_id uuid   NOT NULL,
    metric    text   NOT NULL,
    operation text   NOT NULL CHECK (operation = 'samples_read'),
    dimension text   NOT NULL,
    value     bigint NOT NULL CHECK (value > 0),
    PRIMARY KEY (day, tenant_id, metric, operation, dimension),
    CHECK ((metric = 'api_requests' AND dimension IN ('2xx', '3xx', '4xx', '5xx'))
        OR (metric = 'api_sample_results' AND dimension IN ('empty', 'nonempty')))
);

-- One row per api process and start. Everything the run observed before flushed_through is
-- stored. flush_seq is the last flush written, so a flush sent twice counts once. closed_at is
-- set by the last flush of a process that stops, or by another process once the run has not
-- flushed for 2 minutes.
CREATE TABLE ohs_core.hosted_runs (
    run_id          uuid        PRIMARY KEY,
    started_at      timestamptz NOT NULL,
    flush_seq       bigint      NOT NULL DEFAULT 0,
    flushed_through timestamptz NOT NULL,
    closed_at       timestamptz
);

-- What was lost, and between which instants, both included. abandoned: a process went without
-- closing its run. cut_off: it was still there, but the database had closed or forgotten its
-- run; with the nil UUID as run_id, the etl processes could not look for first live syncs in time.
-- dropped: more distinct counts than it holds in memory. expired: events deleted after 7 days
-- that no forwarder had acknowledged, one row for each day that had any; run_id is the run that
-- deleted them. dropped is how many reads or events were lost, NULL when nobody can know.
CREATE TABLE ohs_core.hosted_gaps (
    id          bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    run_id      uuid        NOT NULL,
    gap_from    timestamptz NOT NULL,
    gap_through timestamptz NOT NULL,
    reason      text        NOT NULL CHECK (reason IN ('abandoned', 'cut_off', 'dropped', 'expired')),
    dropped     bigint      CHECK (dropped >= 0),
    CHECK (gap_from <= gap_through)
);

-- What a forwarder in another process reads, and the one thing it may change. The views and the
-- function run with the rights of their owner, so a role that holds
--   GRANT USAGE ON SCHEMA ohs_hosted
--   GRANT SELECT ON ohs_hosted.state, ohs_hosted.events, ohs_hosted.counters, ohs_hosted.gaps
--   GRANT EXECUTE ON FUNCTION ohs_hosted.acknowledge(uuid[])
-- needs nothing else, and can read no other table of Open Health Sync. The operator creates that
-- role (docs/observability.md).
CREATE SCHEMA ohs_hosted;

-- One row, always. Everything earlier than watermark is stored and will not change: every open
-- run has flushed later than that, or, with none open, the last one stopped there. Only a
-- first_live_sync that was noted late can still follow. The minute is for hosts whose clocks
-- differ. In whole milliseconds, for a reader that has no finer clock.
CREATE VIEW ohs_hosted.state AS
SELECT date_trunc('milliseconds', coalesce(min(flushed_through) FILTER (WHERE closed_at IS NULL), max(flushed_through))
           - interval '1 minute') AS watermark,
       min(started_at) AS collecting_since
FROM ohs_core.hosted_runs;

CREATE VIEW ohs_hosted.events WITH (security_barrier) AS
SELECT e.event_id, e.tenant_id, e.kind AS name, e.occurred_at
FROM ohs_core.hosted_events e JOIN ohs_hosted.state s ON e.occurred_at < s.watermark
WHERE e.acknowledged_at IS NULL;

CREATE VIEW ohs_hosted.counters AS
SELECT day, tenant_id, metric,
       CASE metric WHEN 'api_requests' THEN jsonb_build_object('operation', operation, 'response_class', dimension)
                   ELSE jsonb_build_object('result', dimension) END AS dimensions,
       value
FROM ohs_core.hosted_counters;

-- gap_through is the first millisecond after the gap. no_run is the time from the end of every
-- run so far to the start of the next, when it is more than a restart takes. A run that is open
-- covers all of it: if its process is gone, that becomes an abandoned gap.
CREATE VIEW ohs_hosted.gaps AS
SELECT date_trunc('milliseconds', g.lost_from) AS gap_from,
       date_trunc('milliseconds', g.lost_through) + interval '1 millisecond' AS gap_through,
       g.reason
FROM (
    SELECT gap_from AS lost_from, gap_through AS lost_through, reason FROM ohs_core.hosted_gaps
    UNION ALL
    SELECT covered, started_at, 'no_run' FROM (
        SELECT started_at, max(coalesce(closed_at, 'infinity')) OVER (ORDER BY started_at, run_id
            ROWS BETWEEN UNBOUNDED PRECEDING AND 1 PRECEDING) AS covered
        FROM ohs_core.hosted_runs) r
    WHERE covered < started_at - interval '60 seconds'
) g;

-- Marks the events a forwarder has delivered and returns how many it marked: one marked before,
-- or unknown, does not count. A marked event leaves the view and expires like the others.
CREATE FUNCTION ohs_hosted.acknowledge(event_ids uuid[]) RETURNS integer
LANGUAGE sql SECURITY DEFINER SET search_path = pg_catalog, pg_temp
AS $$
    WITH delivered AS (
        SELECT event_id FROM ohs_core.hosted_events
        WHERE event_id = ANY (event_ids) AND acknowledged_at IS NULL
        ORDER BY tenant_id, kind, day
        FOR UPDATE
    ), marked AS (
        UPDATE ohs_core.hosted_events e SET acknowledged_at = now() FROM delivered d WHERE e.event_id = d.event_id
        RETURNING 1)
    SELECT count(*)::integer FROM marked
$$;
REVOKE ALL ON FUNCTION ohs_hosted.acknowledge(uuid[]) FROM PUBLIC;
