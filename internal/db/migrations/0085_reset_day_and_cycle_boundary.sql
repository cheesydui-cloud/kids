-- Monthly reset day coexists with the rolling N-day window.
-- 0 keeps traffic_reset_days. 1-28 is that calendar day. 29-31 means the
-- last day of the month. The boundary columns remember how much of the
-- reset hour was already in the ledger, so a mid-hour reset can still be
-- replayed without charging the earlier part of that hour again.
ALTER TABLE users ADD COLUMN traffic_reset_day INTEGER NOT NULL DEFAULT 0;
ALTER TABLE users ADD COLUMN cycle_boundary_hour TEXT NOT NULL DEFAULT '';
ALTER TABLE users ADD COLUMN cycle_boundary_up INTEGER NOT NULL DEFAULT 0;
ALTER TABLE users ADD COLUMN cycle_boundary_down INTEGER NOT NULL DEFAULT 0;
ALTER TABLE users ADD COLUMN cycle_boundary_billed INTEGER NOT NULL DEFAULT 0;
