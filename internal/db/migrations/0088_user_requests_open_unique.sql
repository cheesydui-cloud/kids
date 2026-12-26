-- Audit C2: one open request per (user, kind). The partial unique
-- index itself is created by the Go conversion pass in db.Open
-- (DedupeOpenUserRequests), AFTER pre-existing duplicate open rows
-- have been closed — creating it here would fail on exactly the
-- legacy databases that carry duplicates and stop the panel from
-- starting (the same ordering trap the node-secret index avoided
-- in v0.25.16). This file only marks the schema step.
SELECT 1;
