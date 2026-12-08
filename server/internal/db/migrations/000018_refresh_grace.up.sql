-- A redeemed refresh token stays redeemable for a short grace period (an
-- agent that lost the response retries with it); replaced_by names the
-- token it was exchanged for.
ALTER TABLE refresh_tokens ADD COLUMN IF NOT EXISTS rotated_at TIMESTAMP WITH TIME ZONE;
ALTER TABLE refresh_tokens ADD COLUMN IF NOT EXISTS replaced_by TEXT;

-- Same predicate as the unique idx_jobs_one_open, which serves the same queries.
DROP INDEX IF EXISTS idx_jobs_open;
-- Every refresh token query filters by mac_address (idx_refresh_tokens_mac_address).
DROP INDEX IF EXISTS idx_refresh_tokens_token_hash;
