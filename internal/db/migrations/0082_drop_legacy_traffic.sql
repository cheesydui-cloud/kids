-- The hourly ledgers and the five materialized counters are the only
-- traffic store. Bandwidth rate_mbps is a shaper and stays.

DROP INDEX IF EXISTS idx_daily_user_traffic_day;
DROP INDEX IF EXISTS idx_daily_node_raw_traffic_day;
DROP TABLE IF EXISTS daily_user_traffic;
DROP TABLE IF EXISTS daily_node_raw_traffic;
DROP TABLE IF EXISTS hourly_raw_traffic;
DROP TABLE IF EXISTS node_raw_traffic;

ALTER TABLE users DROP COLUMN traffic_used_bytes;
ALTER TABLE users DROP COLUMN total_traffic_used_bytes;
ALTER TABLE users DROP COLUMN billing_rate;
ALTER TABLE users DROP COLUMN traffic_up_bytes;
ALTER TABLE users DROP COLUMN traffic_down_bytes;
ALTER TABLE users DROP COLUMN total_traffic_up_bytes;
ALTER TABLE users DROP COLUMN total_traffic_down_bytes;

ALTER TABLE nodes DROP COLUMN rate_multiplier;
ALTER TABLE nodes DROP COLUMN unidirectional;

ALTER TABLE node_hops DROP COLUMN traffic_multiplier;

ALTER TABLE rule_hops DROP COLUMN last_bytes;
ALTER TABLE rule_hops DROP COLUMN last_bytes_up;
ALTER TABLE rule_hops DROP COLUMN last_bytes_down;
ALTER TABLE rule_hops DROP COLUMN total_bytes;
ALTER TABLE rule_hops DROP COLUMN billed_bytes;

ALTER TABLE rules DROP COLUMN exit_bytes;

ALTER TABLE user_nodes DROP COLUMN traffic_used_bytes;
