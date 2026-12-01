-- Backfill hop_map from rule_hops.
--
-- hop_map is normally written when a rule is rebuilt, so every rule that was
-- created before this table existed has no row. ApplyLedger resolves a counter
-- sample by hop_key and treats an unknown key as unattributable, which meant
-- those rules recorded no billed traffic at all: the bytes landed in
-- traffic_unattributed and the user's cycle counter never moved.
--
-- The frozen columns mirror writeHopMapsForRule exactly:
--   is_last   the hop with the largest position in the rule
--   seg_first the hop with the smallest position in its own segment
--   one_way   the owner's switch at backfill time
-- ON CONFLICT keeps a row that a rebuild already wrote.
INSERT INTO hop_map(node_id, hop_key, proto, port, hop_id, rule_id, user_id,
                    via_node_id, exit_host, exit_port, is_last, position, one_way, seg_first)
SELECT
  rh.node_id,
  rh.hop_key,
  rh.proto,
  rh.listen_port,
  rh.id,
  rh.rule_id,
  COALESCE(r.owner_id, 0),
  rh.via_node_id,
  COALESCE(r.exit_host, ''),
  COALESCE(r.exit_port, 0),
  CASE WHEN rh.position = (
         SELECT MAX(x.position) FROM rule_hops x WHERE x.rule_id = rh.rule_id
       ) THEN 1 ELSE 0 END,
  rh.position,
  COALESCE(u.unidirectional, 0),
  CASE WHEN rh.position = (
         SELECT MIN(y.position) FROM rule_hops y
         WHERE y.rule_id = rh.rule_id AND y.via_node_id = rh.via_node_id
       ) THEN 1 ELSE 0 END
FROM rule_hops rh
JOIN rules r ON r.id = rh.rule_id
LEFT JOIN users u ON u.id = r.owner_id
WHERE rh.hop_key <> ''
ON CONFLICT(node_id, hop_key) DO NOTHING;
