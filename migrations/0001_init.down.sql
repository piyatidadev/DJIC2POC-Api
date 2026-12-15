DROP TABLE IF EXISTS audit_log;
DROP FUNCTION IF EXISTS audit_log_append_only();
DROP TABLE IF EXISTS refresh_token;
DROP TABLE IF EXISTS users;
-- Extensions are left in place: other databases objects may depend on them.
