-- Indexes for reading the ledger by owner and by rule.
--
-- The primary key is (hour, user_id, rule_id), which serves time-range scans
-- only. Every per-user and per-rule figure filters on the second or third
-- column across all hours, so without these an account page or a rules table
-- walks the whole ledger.
CREATE INDEX IF NOT EXISTS idx_traffic_user_hour ON traffic(user_id, hour);
CREATE INDEX IF NOT EXISTS idx_traffic_rule_hour ON traffic(rule_id, hour);
