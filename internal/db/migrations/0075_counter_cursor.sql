-- Kernel absolute totals live here, one row per hop identity. The panel
-- subtracts the stored total from the next report. A re-sent report then
-- produces a zero delta, so a lost write is repaired by the next sample
-- rather than by an acknowledgement frame.
CREATE TABLE counter_cursor (
  node_id  INTEGER NOT NULL,
  hop_key  TEXT    NOT NULL,
  proto    TEXT    NOT NULL,
  port     INTEGER NOT NULL,
  cum_up   INTEGER NOT NULL,
  cum_down INTEGER NOT NULL,
  PRIMARY KEY (node_id, hop_key)
);
