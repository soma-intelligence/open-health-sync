-- SPDX-License-Identifier: AGPL-3.0-only
--
-- Resumable uploads and the server-side import of a file export (the Apple
-- Health export.zip a person uploads from a browser).
--
-- uploads: one upload session. The client declares the size and SHA-256 of
-- the file, then sends it in chunks of chunk_size bytes, in order.
-- received_bytes is how far it got (what a resume starts from). hash_state is
-- the running SHA-256 state of the bytes received (Go's binary encoding of
-- sha256.digest), so completing a 5 GB upload checks the hash without reading
-- the file again. status: open (receiving), completed (an import was
-- started), cancelled, expired (expires_at passed while open), rejected (the
-- bytes received do not match the declared SHA-256). At most one
-- open upload per user.
--
-- upload_chunks: the chunks received, one raw store object each, under
-- uploads/<tenant>/<user>/<upload>/ (outside raw/: they are not raw objects
-- and the ETL never reads them), sealed to the user's key like every raw
-- object. sha256 is the plain SHA-256 of the chunk, to answer a chunk sent
-- twice. The objects are deleted once the import ends, the upload is
-- cancelled or it expires.
--
-- imports: one import job. state: queued, running, done, failed. The counts
-- are of records, lines and parts, and lines_by_type holds type identifiers
-- and counts only, never a value. error_code is one of a short list the API
-- documents. A failed run is retried (attempts) until it fails for good.
--
-- Every table carries tenant_id and user_id: erasing a user deletes their
-- rows like those of every other ohs_sync table.
CREATE TABLE ohs_sync.uploads (
    id             uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id      uuid        NOT NULL,
    user_id        uuid        NOT NULL,
    source         text        NOT NULL,
    size_bytes     bigint      NOT NULL CHECK (size_bytes > 0),
    sha256         text        NOT NULL CHECK (sha256 ~ '^[0-9a-f]{64}$'),
    chunk_size     integer     NOT NULL CHECK (chunk_size > 0),
    received_bytes bigint      NOT NULL DEFAULT 0 CHECK (received_bytes >= 0 AND received_bytes <= size_bytes),
    hash_state     bytea,
    status         text        NOT NULL DEFAULT 'open'
                   CHECK (status IN ('open', 'completed', 'cancelled', 'expired', 'rejected')),
    created_at     timestamptz NOT NULL DEFAULT now(),
    updated_at     timestamptz NOT NULL DEFAULT now(),
    expires_at     timestamptz NOT NULL
);
CREATE UNIQUE INDEX uploads_one_open_per_user ON ohs_sync.uploads (tenant_id, user_id) WHERE status = 'open';
CREATE INDEX uploads_user ON ohs_sync.uploads (tenant_id, user_id, created_at DESC);
CREATE INDEX uploads_open_expiry ON ohs_sync.uploads (expires_at) WHERE status = 'open';

CREATE TABLE ohs_sync.upload_chunks (
    upload_id  uuid    NOT NULL REFERENCES ohs_sync.uploads (id) ON DELETE CASCADE,
    tenant_id  uuid    NOT NULL,
    user_id    uuid    NOT NULL,
    idx        integer NOT NULL CHECK (idx >= 0),
    key        text    NOT NULL,
    size_bytes integer NOT NULL CHECK (size_bytes > 0),
    sha256     text    NOT NULL,
    PRIMARY KEY (upload_id, idx)
);
CREATE INDEX upload_chunks_user ON ohs_sync.upload_chunks (tenant_id, user_id);

CREATE TABLE ohs_sync.imports (
    id              uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id       uuid        NOT NULL,
    user_id         uuid        NOT NULL,
    upload_id       uuid        NOT NULL,
    source          text        NOT NULL,
    state           text        NOT NULL DEFAULT 'queued'
                    CHECK (state IN ('queued', 'running', 'done', 'failed')),
    batch           text,
    records_read    bigint      NOT NULL DEFAULT 0,
    lines           bigint      NOT NULL DEFAULT 0,
    parts_stored    integer     NOT NULL DEFAULT 0,
    parts_duplicate integer     NOT NULL DEFAULT 0,
    lines_by_type   jsonb       NOT NULL DEFAULT '{}',
    skipped_by_type jsonb       NOT NULL DEFAULT '{}',
    invalid_by_type jsonb       NOT NULL DEFAULT '{}',
    bytes_total     bigint      NOT NULL DEFAULT 0,
    bytes_read      bigint      NOT NULL DEFAULT 0,
    error_code      text,
    attempts        integer     NOT NULL DEFAULT 0,
    not_before      timestamptz NOT NULL DEFAULT now(),
    heartbeat_at    timestamptz,
    created_at      timestamptz NOT NULL DEFAULT now(),
    started_at      timestamptz,
    finished_at     timestamptz
);
CREATE INDEX imports_user ON ohs_sync.imports (tenant_id, user_id, created_at DESC);
CREATE INDEX imports_pending ON ohs_sync.imports (not_before) WHERE state IN ('queued', 'running');
