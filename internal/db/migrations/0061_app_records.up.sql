-- SPDX-License-Identifier: AGPL-3.0-only
--
-- App records: JSON documents the tenant's own app keeps for a user (a journal page, a
-- check-in, a questionnaire answer) in collections the app names, and keeps in step between
-- the user's devices. A record is changed on top of the revision the device last saw and
-- lists read what changed after a revision (docs/app-records.md).
--
-- The id is the app's, so it is unique within one user's collection only: another user may
-- hold the same one. payload is NULL on a tombstone, and under the vault, where the
-- document is in sealed (docs/specs/vault.md).
CREATE TABLE ohs_data.app_records (
    tenant_id  uuid        NOT NULL,
    user_id    uuid        NOT NULL,
    collection text        NOT NULL,
    id         uuid        NOT NULL,
    revision   bigint      NOT NULL,
    deleted    boolean     NOT NULL DEFAULT false,
    payload    jsonb,
    sealed     bytea,
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, user_id, collection, id),
    CONSTRAINT app_records_revision_check CHECK (revision > 0),
    CONSTRAINT app_records_payload_check CHECK (jsonb_typeof(payload) = 'object'),
    CONSTRAINT app_records_deleted_check CHECK (
        CASE WHEN deleted THEN payload IS NULL ELSE payload IS NOT NULL OR sealed IS NOT NULL END)
);
CREATE UNIQUE INDEX app_records_revision ON ohs_data.app_records (tenant_id, user_id, collection, revision);
CREATE INDEX app_records_tombstones ON ohs_data.app_records (updated_at) WHERE deleted;

-- One row per collection of a user: the last revision given in it, and the highest revision
-- of a tombstone purged from it (a device whose cursor is older missed a deletion and reads
-- the collection again). Its row lock orders the writers of a collection, so a revision is
-- never visible before a lower one.
CREATE TABLE ohs_data.app_record_collections (
    tenant_id       uuid   NOT NULL,
    user_id         uuid   NOT NULL,
    collection      text   NOT NULL,
    revision        bigint NOT NULL DEFAULT 0,
    purged_revision bigint NOT NULL DEFAULT 0,
    PRIMARY KEY (tenant_id, user_id, collection),
    CONSTRAINT app_record_collections_name_check CHECK (collection ~ '^[a-z][a-z0-9_]{0,63}$'),
    CONSTRAINT app_record_collections_purged_check CHECK (purged_revision BETWEEN 0 AND revision)
);
