-- SPDX-License-Identifier: AGPL-3.0-only
-- Where the background pass that applies new rules to stored records is, per user. A user is due without a
-- row, under an older version of the rules, or when a pass was requested. Nothing here is a health value.
--
-- rules is the version the last finished pass applied, pass_rules the one of the pass under way: a pass cut
-- by an upgrade starts again, since the newer rules may add a step before the one it had reached.
--
-- attempts counts the failures at the place the pass has reached, retry_at is when to try again, and
-- failed_at when the records of failed_part, a part of a step, first failed to open. set_aside names the
-- parts the last pass went past because of that.
CREATE TABLE ohs_sync.restates (
    tenant_id    uuid        NOT NULL,
    user_id      uuid        NOT NULL,
    rules        integer     NOT NULL DEFAULT 0,
    pass_rules   integer     NOT NULL DEFAULT 0,
    requested_at timestamptz,
    started_at   timestamptz,
    step         text        NOT NULL DEFAULT '',
    after        text        NOT NULL DEFAULT '',
    attempts     integer     NOT NULL DEFAULT 0,
    retry_at     timestamptz,
    failed_at    timestamptz,
    failed_part  text        NOT NULL DEFAULT '',
    set_aside    text[]      NOT NULL DEFAULT '{}',
    PRIMARY KEY (tenant_id, user_id)
);
CREATE INDEX restates_due ON ohs_sync.restates (rules, requested_at);
