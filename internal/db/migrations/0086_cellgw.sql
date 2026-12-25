-- Cellular gateway (cellgw) phase 1: per-node runtime status reported
-- by the agent, and one-time profile-download tokens. The gateway
-- configuration itself lives in settings (keys cellgw.config.<node_id>
-- and cellgw.enabled.<node_id>), grouped by profile inside the JSON
-- document, matching the po0fw settings pattern. Counters here are
-- display-only and never feed the traffic ledger.
CREATE TABLE IF NOT EXISTS cellgw_status (
    node_id       INTEGER PRIMARY KEY,
    running       INTEGER NOT NULL DEFAULT 0,
    restarts      INTEGER NOT NULL DEFAULT 0,
    last_error    TEXT    NOT NULL DEFAULT '',
    status_json   TEXT    NOT NULL DEFAULT '',
    counters_json TEXT    NOT NULL DEFAULT '',
    updated_at    INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS cellgw_downloads (
    token      TEXT PRIMARY KEY,
    node_id    INTEGER NOT NULL,
    profile    TEXT    NOT NULL DEFAULT 'default',
    expires_at INTEGER NOT NULL,
    created_at INTEGER NOT NULL DEFAULT 0
);
