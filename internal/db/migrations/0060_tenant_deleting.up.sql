-- SPDX-License-Identifier: AGPL-3.0-only
--
-- A tenant can be deleted (`ohs admin tenant delete`, DELETE /v1/admin/tenants/{tenant_id}).
-- A tenant with no user goes at once. One with users is marked deleting: its keys are
-- revoked, its users are erased one by one by the deletion worker, and the worker removes
-- the tenant row once its last user is gone. deleting_at is when the deletion was asked;
-- NULL is a tenant in use.
ALTER TABLE ohs_core.tenants ADD COLUMN deleting_at timestamptz;
