-- SPDX-License-Identifier: AGPL-3.0-only
--
-- Back to users without the synthetic flag. The metadata.synthetic stamp on
-- their records stays (it is part of the sealed metadata).
DROP INDEX IF EXISTS ohs_core.end_users_synthetic;
ALTER TABLE ohs_core.end_users DROP COLUMN synthetic;
