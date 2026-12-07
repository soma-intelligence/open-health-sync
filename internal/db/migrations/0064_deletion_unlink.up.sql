-- SPDX-License-Identifier: AGPL-3.0-only
--
-- Deleting a person unlinks by default (docs/deletion-unlink.md): the user
-- row, its identifiers, tokens, connections and every sync record go, and the
-- health data stays under a new random subject id that nothing stored links
-- back to the person. mode = 'erase' keeps the full erasure of before.
--
-- deletion_jobs.mode is the mode of a whole-user job (provider IS NULL);
-- jobs queued before this migration are erasures. subject_id is the subject
-- the data moves to while the job runs, so a retried job resumes the same
-- move. It is the only stored link between the person and the subject, and
-- the job sets it back to NULL in the transaction that finishes it.
--
-- The subject is an end_users row with status 'unlinked': no external_ref,
-- no time zone, created_at at the start of the day of the move. It holds the
-- vault keys the moved data is sealed under (the foreign key of vault_keys
-- needs a user row). Every read, list, count and job of the API looks at
-- active users only, so a subject is never listed, read or synced.
ALTER TABLE ohs_core.deletion_jobs
    ADD COLUMN mode text NOT NULL DEFAULT 'erase' CHECK (mode IN ('erase', 'unlink')),
    ADD COLUMN subject_id uuid;

ALTER TABLE ohs_core.end_users DROP CONSTRAINT end_users_status_check;
ALTER TABLE ohs_core.end_users ADD CONSTRAINT end_users_status_check
    CHECK (status IN ('active', 'deleting', 'unlinked'));
