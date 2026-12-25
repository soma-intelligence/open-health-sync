-- SPDX-License-Identifier: AGPL-3.0-only
--
-- Whether a sealed sleep session holds sleep: some time asleep, never how much. The figures of a sealed
-- row cannot be read in SQL, and the merged view must not let a time in bed without a stage hide the
-- session that has the stages (api/read/merge.go, holdsSleep).
--
-- NULL on a clear row, whose figures say it, as source_key is NULL there. NULL also on a row sealed before
-- this migration: SQL cannot open it. The view ranks such a row as one that holds sleep, which is how it
-- ranked before, and the ETL fills the column when it reads the night again.
ALTER TABLE ohs_data.sleep_sessions ADD COLUMN has_sleep boolean;
