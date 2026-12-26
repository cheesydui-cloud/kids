-- Audit C7: API tokens gain an OPTIONAL expiry (0 = never, the
-- historic behaviour). A leaked token was valid until manually
-- disabled; callers can now mint time-boxed tokens.
ALTER TABLE api_tokens ADD COLUMN expires_at INTEGER NOT NULL DEFAULT 0;
