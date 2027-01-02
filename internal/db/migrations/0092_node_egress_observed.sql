-- Panel-observed egress (v0.26.7): the source address of the agent's own
-- control connection, recorded by the panel on hello/heartbeat. On a NAT
-- box the agent's self-probe returns its private LAN address (useless as
-- an egress identity), while the connection's source address IS the
-- machine's public NAT address — the identity the next hop actually sees.
-- Only public IPv4 values are ever stored here. Existing private values
-- in egress_ip_probed (written by v0.26.6) are left in place; readers
-- filter non-public values out, so old rows self-heal with no cleanup.
ALTER TABLE nodes ADD COLUMN egress_ip_observed TEXT NOT NULL DEFAULT '';
ALTER TABLE nodes ADD COLUMN egress_ip_observed_at INTEGER NOT NULL DEFAULT 0;
