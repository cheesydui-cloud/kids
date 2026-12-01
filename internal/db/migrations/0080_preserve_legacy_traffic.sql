-- Fold the counters this cutover deletes into the hourly ledgers first.
-- The 1970-01-01T00 hour is a lifetime lump: it stays in totals and stays
-- out of the current cycle and the 24h chart. A day or hour that already
-- has ledger rows is left alone so the dual-write period is not counted twice.
-- total_billed was filled from the old lifetime column and is not charged again.

INSERT INTO traffic(hour, user_id, rule_id, up, down, billed)
SELECT d.day || 'T00', d.user_id, 0, d.raw_bytes, 0, 0
FROM daily_user_traffic d
WHERE NOT EXISTS (
  SELECT 1 FROM traffic t
  WHERE t.user_id = d.user_id
    AND substr(t.hour, 1, 10) = d.day
    AND t.hour <> '1970-01-01T00'
)
ON CONFLICT(hour, user_id, rule_id) DO NOTHING;

INSERT INTO traffic(hour, user_id, rule_id, up, down, billed)
SELECT '1970-01-01T00', owner_id, 0, SUM(exit_bytes), 0, SUM(exit_bytes)
FROM rules
WHERE owner_id IS NOT NULL
GROUP BY owner_id
HAVING SUM(exit_bytes) > 0
ON CONFLICT(hour, user_id, rule_id) DO NOTHING;

INSERT INTO traffic(hour, user_id, rule_id, up, down, billed)
SELECT '1970-01-01T00', u.id, 0, u.total_traffic_up_bytes, u.total_traffic_down_bytes, 0
FROM users u
WHERE (u.total_traffic_up_bytes > 0 OR u.total_traffic_down_bytes > 0)
  AND NOT EXISTS (SELECT 1 FROM traffic t WHERE t.user_id = u.id)
ON CONFLICT(hour, user_id, rule_id) DO NOTHING;

INSERT INTO traffic_node(hour, node_id, up, down)
SELECT d.day || 'T00', d.node_id, d.raw_bytes, 0
FROM daily_node_raw_traffic d
WHERE NOT EXISTS (
  SELECT 1 FROM traffic_node t
  WHERE t.node_id = d.node_id AND substr(t.hour, 1, 10) = d.day
)
ON CONFLICT(hour, node_id) DO NOTHING;

INSERT INTO traffic_node(hour, node_id, up, down)
SELECT h.hour, 0, h.raw_bytes, 0
FROM hourly_raw_traffic h
WHERE NOT EXISTS (SELECT 1 FROM traffic_node t WHERE t.hour = h.hour)
ON CONFLICT(hour, node_id) DO NOTHING;

INSERT INTO traffic_node(hour, node_id, up, down)
SELECT '1970-01-01T00', n.node_id,
       n.raw_bytes - COALESCE((SELECT SUM(t.up + t.down) FROM traffic_node t WHERE t.node_id = n.node_id), 0),
       0
FROM node_raw_traffic n
WHERE n.raw_bytes > COALESCE((SELECT SUM(t.up + t.down) FROM traffic_node t WHERE t.node_id = n.node_id), 0)
ON CONFLICT(hour, node_id) DO NOTHING;
