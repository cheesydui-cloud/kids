-- Fill the quota counters from the counters the panel already shows, before
-- any reader switches to them. Account billed matches the existing
-- used × billing_rate rounding (rate ≤ 0 counts as 1). Line and exit raw
-- columns were filled when they were added; this pass covers a row whose
-- used counter is still the one the UI reads. cycle_start is the current
-- window boundary when the account has a reset period, otherwise now.
UPDATE users SET
  cycle_billed = CAST(ROUND(traffic_used_bytes * CASE WHEN billing_rate > 0 THEN billing_rate ELSE 1.0 END) AS INTEGER),
  total_billed = CAST(ROUND(total_traffic_used_bytes * CASE WHEN billing_rate > 0 THEN billing_rate ELSE 1.0 END) AS INTEGER)
WHERE cycle_billed = 0 AND total_billed = 0 AND (traffic_used_bytes > 0 OR total_traffic_used_bytes > 0);

UPDATE users SET cycle_start = CASE
  WHEN traffic_reset_days > 0 THEN created_at + ((strftime('%s','now') - created_at) / (traffic_reset_days * 86400)) * (traffic_reset_days * 86400)
  ELSE strftime('%s','now')
END
WHERE cycle_start = 0;
