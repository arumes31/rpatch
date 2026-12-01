-- Pending upgrades (name, versions, security flag) from the last check.
ALTER TABLE nodes ADD COLUMN IF NOT EXISTS pending_packages JSONB;
