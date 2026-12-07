-- SPDX-License-Identifier: AGPL-3.0-only
--
-- An upload may be any file a person exports from a health app, not only the
-- Apple Health export.zip: Google Takeout, Health Connect, Samsung Health and
-- Garmin exports, FIT, GPX and TCX files, CSV and JSON files.
--
-- uploads.format is the format the client named when it created the upload
-- (NULL: recognized from the bytes once complete). imports.format is the
-- format the import read, named or recognized. Both are short identifiers the
-- API documents (internal/intake.Formats); the source of a new upload is
-- 'file' unless it is an Apple Health export.
ALTER TABLE ohs_sync.uploads ADD COLUMN format text
    CHECK (format IS NULL OR format ~ '^[a-z_]{1,32}$');
ALTER TABLE ohs_sync.imports ADD COLUMN format text
    CHECK (format IS NULL OR format ~ '^[a-z_]{1,32}$');
