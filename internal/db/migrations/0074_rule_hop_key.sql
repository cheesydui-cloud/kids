-- Every hop needs a stable identity that survives port reuse. Counters on the
-- wire are still located by (listen_port, proto); that pair is ambiguous once
-- a rule is deleted and another takes the same port.
ALTER TABLE rule_hops ADD COLUMN hop_key TEXT NOT NULL DEFAULT '';

UPDATE rule_hops SET hop_key = lower(hex(randomblob(8))) WHERE hop_key = '';

-- Empty keys are not identities. A partial index lets fixtures and any writer
-- that still omits the column insert the default without colliding, while
-- real keys stay unique.
CREATE UNIQUE INDEX idx_rule_hops_hop_key ON rule_hops(hop_key) WHERE hop_key <> '';
