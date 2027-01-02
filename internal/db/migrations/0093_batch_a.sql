-- Batch A (v0.26.8): node traffic packs, persisted alert state, daily reports.
-- Nodes gain an optional monthly traffic pack (bytes; 0 = not enabled) and
-- the pack's reset day of month (1-31; 0 = calendar month). Existing rows
-- default to 0, so old nodes are completely unaffected.
ALTER TABLE nodes ADD COLUMN traffic_pack_bytes INTEGER NOT NULL DEFAULT 0;
ALTER TABLE nodes ADD COLUMN traffic_reset_day INTEGER NOT NULL DEFAULT 0;

-- alert_state is the small persisted home for alert/engine latches that
-- used to live only in memory: segment-degradation alert state, auto-switch
-- group suppression/fuse bookkeeping, unattributed-traffic alert state and
-- node traffic-pack alert levels. Written only when a state changes, read
-- back at startup, so a panel restart no longer re-fires an ongoing alert.
CREATE TABLE alert_state (
  key        TEXT PRIMARY KEY,
  value      TEXT NOT NULL DEFAULT '',
  updated_at INTEGER NOT NULL DEFAULT 0
);

-- daily_reports keeps every admin daily report the panel produced, with a
-- sent flag: a report that had no push channel configured is stored here
-- with sent = 0 instead of pretending it was delivered.
CREATE TABLE daily_reports (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  day        TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  sent       INTEGER NOT NULL DEFAULT 0,
  channel    TEXT NOT NULL DEFAULT '',
  body       TEXT NOT NULL DEFAULT ''
);
CREATE INDEX idx_daily_reports_day ON daily_reports(day);
