DROP FUNCTION IF EXISTS telemetry_drop_partitions(integer);
DROP FUNCTION IF EXISTS telemetry_ensure_partitions(integer);
DROP TABLE IF EXISTS telemetry_point;   -- drops every partition with it
DROP TABLE IF EXISTS flight;
