-- Multi-line auto-switching (线路组): a rule gains an optional line group
-- holding several candidate chains (ordered via_node_ids lists). Exactly one
-- candidate is active at any time and rules.via_node_ids always mirrors the
-- active candidate, so the data plane, billing and subscriptions see an
-- ordinary rule. Segment quality is sampled panel-side from the existing
-- probe primitive; switches reuse the rule-edit regeneration path.
-- This migration only creates new tables — no existing table is touched.

CREATE TABLE line_groups (
  id            INTEGER PRIMARY KEY AUTOINCREMENT,
  rule_id       INTEGER NOT NULL UNIQUE REFERENCES rules(id) ON DELETE CASCADE,
  owner_id      INTEGER NOT NULL,
  name          TEXT NOT NULL DEFAULT '',
  mode          TEXT NOT NULL DEFAULT 'auto'
                CHECK(mode IN ('auto','pinned')),
  active_chain  INTEGER NOT NULL,
  last_switch_at INTEGER NOT NULL DEFAULT 0,
  drift         INTEGER NOT NULL DEFAULT 0,
  created_at    INTEGER NOT NULL,
  updated_at    INTEGER NOT NULL
);

CREATE TABLE line_group_chains (
  id          INTEGER PRIMARY KEY AUTOINCREMENT,
  group_id    INTEGER NOT NULL REFERENCES line_groups(id) ON DELETE CASCADE,
  name        TEXT NOT NULL DEFAULT '',
  via_node_ids TEXT NOT NULL DEFAULT '[]',
  sort        INTEGER NOT NULL DEFAULT 0,
  last_score  INTEGER,
  last_grade  TEXT NOT NULL DEFAULT 'unknown',
  coarse      INTEGER NOT NULL DEFAULT 0,
  last_eval_at INTEGER NOT NULL DEFAULT 0,
  created_at  INTEGER NOT NULL,
  UNIQUE(group_id, via_node_ids)
);

CREATE TABLE seg_quality (
  from_node_id INTEGER NOT NULL,
  to_node_id   INTEGER NOT NULL,
  target       TEXT NOT NULL DEFAULT '',
  ewma_ms      REAL NOT NULL DEFAULT 0,
  baseline_ms  REAL NOT NULL DEFAULT 0,
  fail_rate    REAL NOT NULL DEFAULT 0,
  jitter_ms    REAL NOT NULL DEFAULT 0,
  samples      INTEGER NOT NULL DEFAULT 0,
  last_ok_at   INTEGER NOT NULL DEFAULT 0,
  last_probe_at INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY(from_node_id, to_node_id, target)
);

CREATE TABLE seg_quality_hist (
  bucket      INTEGER NOT NULL,
  from_node_id INTEGER NOT NULL,
  to_node_id   INTEGER NOT NULL,
  target       TEXT NOT NULL DEFAULT '',
  avg_ms      REAL NOT NULL,
  fail_pct    REAL NOT NULL,
  samples     INTEGER NOT NULL,
  PRIMARY KEY(bucket, from_node_id, to_node_id, target)
);

CREATE TABLE chain_switch_log (
  id          INTEGER PRIMARY KEY AUTOINCREMENT,
  group_id    INTEGER NOT NULL,
  rule_id     INTEGER NOT NULL,
  from_chain  INTEGER,
  to_chain    INTEGER NOT NULL,
  reason      TEXT NOT NULL
              CHECK(reason IN ('hard_fail','quality','manual','rollback')),
  detail      TEXT NOT NULL DEFAULT '',
  actor       TEXT NOT NULL DEFAULT 'system',
  result      TEXT NOT NULL DEFAULT 'pending',
  at          INTEGER NOT NULL
);
CREATE INDEX idx_switch_log_group ON chain_switch_log(group_id, at);
