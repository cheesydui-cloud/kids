-- Immutable hourly ledgers. traffic is the billing domain and records only
-- the last hop. traffic_node is the physical domain and records every hop.
-- Neither table is joined back to live rules: the row freezes the identity
-- it was written with.
CREATE TABLE traffic (
  hour    TEXT    NOT NULL,
  user_id INTEGER NOT NULL,
  rule_id INTEGER NOT NULL,
  up      INTEGER NOT NULL DEFAULT 0,
  down    INTEGER NOT NULL DEFAULT 0,
  billed  INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (hour, user_id, rule_id)
) WITHOUT ROWID;

CREATE TABLE traffic_node (
  hour    TEXT    NOT NULL,
  node_id INTEGER NOT NULL,
  up      INTEGER NOT NULL DEFAULT 0,
  down    INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (hour, node_id)
) WITHOUT ROWID;

-- hop_map resolves an in-flight sample after the rule row is gone. The
-- frozen columns are the values at the moment the hop was created: a later
-- edit of the rule must not change how an already-tagged sample is billed.
CREATE TABLE hop_map (
  node_id     INTEGER NOT NULL,
  hop_key     TEXT    NOT NULL,
  proto       TEXT    NOT NULL,
  port        INTEGER NOT NULL,
  hop_id      INTEGER NOT NULL,
  rule_id     INTEGER NOT NULL,
  user_id     INTEGER NOT NULL DEFAULT 0,
  via_node_id INTEGER NOT NULL DEFAULT 0,
  exit_host   TEXT    NOT NULL DEFAULT '',
  exit_port   INTEGER NOT NULL DEFAULT 0,
  is_last     INTEGER NOT NULL DEFAULT 0,
  position    INTEGER NOT NULL DEFAULT 0,
  one_way     INTEGER NOT NULL DEFAULT 0,
  -- seg_first marks the hop whose own bytes count toward the line quota.
  -- It is frozen here so a deleted rule can still attribute those bytes
  -- to via_node_id without reading rule_hops.
  seg_first   INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (node_id, hop_key)
);

CREATE INDEX idx_hop_map_port ON hop_map(node_id, proto, port);

-- Bytes the panel could not attach to a hop. Stored so a missing identity
-- is visible instead of disappearing from every quota.
CREATE TABLE traffic_unattributed (
  hour    TEXT    NOT NULL,
  node_id INTEGER NOT NULL,
  reason  TEXT    NOT NULL,
  up      INTEGER NOT NULL DEFAULT 0,
  down    INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (hour, node_id, reason)
) WITHOUT ROWID;
