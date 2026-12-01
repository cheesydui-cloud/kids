-- One-way billing is a user setting frozen on hop_map. A node that was
-- itself one-way still billed uplink-only for two-way users. Freeze that
-- onto the existing map so dropping the node flag does not reopen those hops.
UPDATE hop_map
SET one_way = 1
WHERE one_way = 0
  AND EXISTS (
    SELECT 1 FROM nodes n
    WHERE n.id = hop_map.node_id AND n.unidirectional = 1
  )
  AND EXISTS (
    SELECT 1 FROM users u
    WHERE u.id = hop_map.user_id AND u.unidirectional = 0
  );
