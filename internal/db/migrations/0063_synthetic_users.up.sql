-- SPDX-License-Identifier: AGPL-3.0-only
--
-- A synthetic user is a demo person whose data is generated (the console's
-- and the portal's sample data, POST /v1/admin/tenants/{id}/demo-user, or a
-- user created with "synthetic": true). Its records are stamped
-- metadata.synthetic = true by the ETL, the API returns the flag on the user
-- and on its samples, the pipeline summary counts it apart from real users,
-- and its webhook deliveries and exports carry the label. The flag only goes
-- from false to true: a synthetic user is never turned into a real one.
--
-- Users that the demo route already seeded are found from its audit events,
-- which record "synthetic": true for the user they wrote.
ALTER TABLE ohs_core.end_users ADD COLUMN synthetic boolean NOT NULL DEFAULT false;

UPDATE ohs_core.end_users u SET synthetic = true
WHERE EXISTS (
    SELECT 1 FROM ohs_core.audit_events a
    WHERE a.tenant_id = u.tenant_id AND a.user_id = u.id AND a.detail ->> 'synthetic' = 'true');

CREATE INDEX end_users_synthetic ON ohs_core.end_users (tenant_id) WHERE synthetic;
