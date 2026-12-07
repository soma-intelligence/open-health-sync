-- SPDX-License-Identifier: AGPL-3.0-only
--
-- Back to uploads of Apple Health exports only. Uploads and imports of
-- other formats keep their rows; their source stays 'file'.
ALTER TABLE ohs_sync.imports DROP COLUMN format;
ALTER TABLE ohs_sync.uploads DROP COLUMN format;
