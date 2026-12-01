-- cycle_raw is the raw-byte quota counter. On a line it is the bytes the
-- segment-first hop itself observed, uplink plus downlink, attributed to
-- via_node_id. On an exit it is the last hop, uplink plus downlink. Neither
-- column is multiplied by the billing rate and neither follows the one-way
-- switch. Rows that already exist are filled from the previous counters;
-- those previous counters used the old one-way rule, so the switch to
-- always-both-directions applies only to bytes recorded after this migration.
ALTER TABLE user_nodes ADD COLUMN cycle_raw INTEGER NOT NULL DEFAULT 0;
UPDATE user_nodes SET cycle_raw = traffic_used_bytes WHERE cycle_raw = 0 AND traffic_used_bytes > 0;

ALTER TABLE user_landing_exits ADD COLUMN cycle_raw INTEGER NOT NULL DEFAULT 0;
UPDATE user_landing_exits SET cycle_raw = used_bytes WHERE cycle_raw = 0 AND used_bytes > 0;
