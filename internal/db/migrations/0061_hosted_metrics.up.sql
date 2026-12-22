-- SPDX-License-Identifier: AGPL-3.0-only
-- Provisioning alone can assert that a key is exclusive to an external
-- project. Shared, unverified and newly issued keys default to unknown.
ALTER TABLE ohs_core.api_keys ADD COLUMN hosted_external boolean;

CREATE TABLE ohs_core.hosted_read_events (
    event_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id uuid NOT NULL REFERENCES ohs_core.tenants(id) ON DELETE CASCADE,
    kind text NOT NULL DEFAULT 'api_read_succeeded' CHECK (kind = 'api_read_succeeded'),
    day date NOT NULL,
    occurred_at timestamptz NOT NULL,
    CHECK (day = (occurred_at AT TIME ZONE 'UTC')::date),
    UNIQUE (tenant_id, day)
);

-- Cumulative totals. As each increment is one, value doubles as version.
CREATE TABLE ohs_core.hosted_counters (
    day date NOT NULL,
    metric text NOT NULL,
    dimension text NOT NULL,
    value bigint NOT NULL CHECK (value > 0),
    PRIMARY KEY (day, metric, dimension),
    CHECK ((metric = 'api_requests' AND dimension IN ('2xx','3xx','4xx','5xx'))
        OR (metric = 'api_sample_results' AND dimension IN ('empty','nonempty')))
);

-- A restart invalidates any assumption about the previous in-memory tail.
-- Loss is sticky for the entire run; never infer coverage from event times.
CREATE TABLE ohs_core.hosted_gaps (
    run_id uuid NOT NULL,
    reason text NOT NULL CHECK (reason IN ('restart','loss')),
    detected_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (run_id, reason)
);
