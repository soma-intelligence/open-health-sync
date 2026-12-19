-- SPDX-License-Identifier: AGPL-3.0-only
-- A tenant being deleted looks in use again; its keys stay revoked and its users' deletion
-- jobs still run.
ALTER TABLE ohs_core.tenants DROP COLUMN IF EXISTS deleting_at;
