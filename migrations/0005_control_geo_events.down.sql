DROP TABLE IF EXISTS hms_event;
DROP TABLE IF EXISTS command_log;   -- DROP is not blocked by the delete trigger
DROP FUNCTION IF EXISTS command_log_no_delete();
DROP TABLE IF EXISTS control_session;
DROP TABLE IF EXISTS zone;
