-- billing_rate_milli is billing_rate in thousandths (1.5 -> 1500) so a batch
-- can carry a remainder instead of rounding every batch on its own.
-- cycle_start is the panel timestamp of the current quota window. A batch
-- whose hour is older than that stays in the ledger and does not move the
-- cycle counters. cycle_carry is the unused remainder of the last billed
-- batch, in thousandths of a byte.
ALTER TABLE users ADD COLUMN billing_rate_milli INTEGER NOT NULL DEFAULT 1000;
ALTER TABLE users ADD COLUMN cycle_start        INTEGER NOT NULL DEFAULT 0;
ALTER TABLE users ADD COLUMN cycle_carry        INTEGER NOT NULL DEFAULT 0;
ALTER TABLE users ADD COLUMN cycle_billed       INTEGER NOT NULL DEFAULT 0;
ALTER TABLE users ADD COLUMN total_billed       INTEGER NOT NULL DEFAULT 0;

-- A rate of 0 or below already bills as 1. Keep that reading as 1000 milli.
UPDATE users SET billing_rate_milli = CASE
  WHEN billing_rate <= 0 THEN 1000
  ELSE CAST(ROUND(billing_rate * 1000) AS INTEGER)
END;
