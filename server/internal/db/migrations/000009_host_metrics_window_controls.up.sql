-- Host names shown in the UI, host metrics from the heartbeat, blackout
-- dates and a persistent pause switch for the patch window.
ALTER TABLE nodes ADD COLUMN IF NOT EXISTS display_name VARCHAR(100);
ALTER TABLE nodes ADD COLUMN IF NOT EXISTS metrics JSONB;
ALTER TABLE settings ADD COLUMN IF NOT EXISTS blackout_dates TEXT NOT NULL DEFAULT '';
ALTER TABLE settings ADD COLUMN IF NOT EXISTS paused BOOLEAN NOT NULL DEFAULT false;
CREATE INDEX IF NOT EXISTS jobs_created_at_idx ON jobs (created_at);
