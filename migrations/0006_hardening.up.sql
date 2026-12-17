-- 0006: hardening taken from the external drone_migration_v1_to_v2.sql review.
-- Everything else in that script (the 29 columns, hash/fingerprint uniques,
-- status and size checks, append-only audit log, daily telemetry partitions)
-- is already in 0001-0005.

-- Append-only triggers also fire when a session sets
-- session_replication_role = replica (e.g. pg_restore, logical replication
-- tools), which skips ordinary triggers. A superuser can still drop them; a
-- non-owner app role is what really protects these tables.
ALTER TABLE audit_log ENABLE ALWAYS TRIGGER audit_log_no_update_delete;
ALTER TABLE audit_log ENABLE ALWAYS TRIGGER audit_log_no_truncate;
ALTER TABLE command_log ENABLE ALWAYS TRIGGER command_log_no_delete;
ALTER TABLE command_log ENABLE ALWAYS TRIGGER command_log_no_truncate;

-- c2-server deletes expired refresh tokens every hour
-- (DELETE ... WHERE expires_at < $1); without this it scans the whole table.
CREATE INDEX refresh_token_expires_at_idx ON refresh_token (expires_at);
