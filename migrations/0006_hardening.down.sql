DROP INDEX IF EXISTS refresh_token_expires_at_idx;

ALTER TABLE command_log ENABLE TRIGGER command_log_no_truncate;
ALTER TABLE command_log ENABLE TRIGGER command_log_no_delete;
ALTER TABLE audit_log ENABLE TRIGGER audit_log_no_truncate;
ALTER TABLE audit_log ENABLE TRIGGER audit_log_no_update_delete;
