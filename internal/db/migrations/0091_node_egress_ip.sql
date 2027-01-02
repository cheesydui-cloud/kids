-- Dual-IP nodes (e.g. an NNB Shanghai–Japan IX box): the address the
-- previous hop dials (relay_host, with backend_ip as its CF A record) and
-- the address traffic actually leaves from are two different IPs in two
-- different countries. Give the egress side first-class columns: an admin
-- override (egress_ip) and the agent's latest self-probed outbound address
-- (egress_ip_probed, refreshed on every hello). The effective egress is
-- override, else probed, else the entry address — so existing rows, which
-- default to empty here, keep reading exactly as before ("same as entry").
ALTER TABLE nodes ADD COLUMN egress_ip TEXT NOT NULL DEFAULT '';
ALTER TABLE nodes ADD COLUMN egress_ip_probed TEXT NOT NULL DEFAULT '';
ALTER TABLE nodes ADD COLUMN egress_ip_probed_at INTEGER NOT NULL DEFAULT 0;
