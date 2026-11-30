-- User billing direction. 0 = two-way (uplink + downlink), 1 = uplink only.
-- Existing accounts stay two-way so quota already on the books does not change
-- until an admin flips the switch. A unidirectional node still bills uplink
-- only for traffic observed on that node.
ALTER TABLE users ADD COLUMN unidirectional INTEGER NOT NULL DEFAULT 0;

-- Directional ledgers. Cycle columns reset with the quota window. Lifetime
-- columns reset only when an admin clears the account. Both start at 0:
-- traffic recorded before this upgrade cannot be split into up and down.
ALTER TABLE users ADD COLUMN traffic_up_bytes INTEGER NOT NULL DEFAULT 0;
ALTER TABLE users ADD COLUMN traffic_down_bytes INTEGER NOT NULL DEFAULT 0;
ALTER TABLE users ADD COLUMN total_traffic_up_bytes INTEGER NOT NULL DEFAULT 0;
ALTER TABLE users ADD COLUMN total_traffic_down_bytes INTEGER NOT NULL DEFAULT 0;
