-- SPDX-License-Identifier: AGPL-3.0-only
--
-- Local counts of GET /v1/users/{id}/samples for an instance run as a hosted service
-- (OHS_HOSTED_READ_METRICS, off by default; written by internal/hostedmetrics). Nothing leaves
-- the database, and no row names a user, a key, an address or a health value. Every api
-- process adds what it saw every few seconds. Rows go after 7 days.

-- The first complete read of a project on each UTC day. event_id never changes. occurred_at
-- may still move earlier until every open run has flushed_through later than it.
CREATE TABLE ohs_core.hosted_read_events (
    event_id    uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id   uuid        NOT NULL REFERENCES ohs_core.tenants (id) ON DELETE CASCADE,
    kind        text        NOT NULL DEFAULT 'api_read_succeeded' CHECK (kind = 'api_read_succeeded'),
    day         date        NOT NULL,
    occurred_at timestamptz NOT NULL,
    CHECK (day = (occurred_at AT TIME ZONE 'UTC')::date),
    UNIQUE (tenant_id, day)
);

-- Totals of a UTC day, which only grow. tenant_id is the nil UUID for a request with no valid
-- credential. It references nothing: the total of a day must not fall when a tenant goes.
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

-- What a run lost, and between which instants. abandoned: the process went without closing its
-- run. cut_off: it was still there, away from the database for so long that another process had
-- closed its run. dropped: more distinct counts than it holds in memory. dropped is how many reads were
-- lost, NULL when nobody can know.
CREATE TABLE ohs_core.hosted_gaps (
    id          bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    run_id      uuid        NOT NULL,
    gap_from    timestamptz NOT NULL,
    gap_through timestamptz NOT NULL,
    reason      text        NOT NULL CHECK (reason IN ('abandoned', 'cut_off', 'dropped')),
    dropped     bigint      CHECK (dropped >= 0),
    CHECK (gap_from <= gap_through)
);
