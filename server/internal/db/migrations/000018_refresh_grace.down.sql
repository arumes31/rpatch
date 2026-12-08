CREATE INDEX IF NOT EXISTS idx_refresh_tokens_token_hash ON refresh_tokens(token_hash);
CREATE INDEX IF NOT EXISTS idx_jobs_open ON jobs(state) WHERE state IN ('sent', 'rebooting');
-- Redeemed tokens would become valid again without the column.
DELETE FROM refresh_tokens WHERE rotated_at IS NOT NULL;
ALTER TABLE refresh_tokens DROP COLUMN IF EXISTS replaced_by;
ALTER TABLE refresh_tokens DROP COLUMN IF EXISTS rotated_at;
