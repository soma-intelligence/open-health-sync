-- SPDX-License-Identifier: AGPL-3.0-only
--
-- The subjects of unlinked data have no person to go back to: going down
-- erases them, with their data (every user table is cleared by tenant_id and
-- user_id below; their objects under raw/<tenant>/<subject>/ stay in the raw
-- store, to remove by hand).
DO $$
DECLARE t record;
BEGIN
    FOR t IN SELECT n.nspname, c.relname FROM pg_attribute a
        JOIN pg_class c ON c.oid = a.attrelid JOIN pg_namespace n ON n.oid = c.relnamespace
        WHERE n.nspname IN ('ohs_sync', 'ohs_data') AND a.attname = 'user_id' AND a.attnum > 0
          AND NOT a.attisdropped AND c.relkind IN ('r', 'p')
    LOOP
        EXECUTE format('DELETE FROM %I.%I x USING ohs_core.end_users u
            WHERE u.status = ''unlinked'' AND x.tenant_id = u.tenant_id AND x.user_id = u.id', t.nspname, t.relname);
    END LOOP;
END $$;
DELETE FROM ohs_core.end_users WHERE status = 'unlinked';

ALTER TABLE ohs_core.end_users DROP CONSTRAINT end_users_status_check;
ALTER TABLE ohs_core.end_users ADD CONSTRAINT end_users_status_check CHECK (status IN ('active', 'deleting'));

ALTER TABLE ohs_core.deletion_jobs DROP COLUMN subject_id, DROP COLUMN mode;
