-- Docker container updates (replacing Watchtower): container schedules,
-- a per-host container mode and the Watchtower-style options.
ALTER TABLE patch_schedules ADD COLUMN IF NOT EXISTS kind VARCHAR(16) NOT NULL DEFAULT 'hosts'
    CHECK (kind IN ('hosts', 'containers'));
ALTER TABLE nodes
    ADD COLUMN IF NOT EXISTS container_mode VARCHAR(16) NOT NULL DEFAULT 'after_host'
        CHECK (container_mode IN ('after_host', 'schedule', 'check', 'off')),
    ADD COLUMN IF NOT EXISTS container_schedule_id INT REFERENCES patch_schedules(id) ON DELETE SET NULL,
    ADD COLUMN IF NOT EXISTS containers_pending INT NOT NULL DEFAULT -1,
    ADD COLUMN IF NOT EXISTS containers_checked_at TIMESTAMP WITH TIME ZONE,
    ADD COLUMN IF NOT EXISTS containers_updated_at TIMESTAMP WITH TIME ZONE;
ALTER TABLE settings
    ADD COLUMN IF NOT EXISTS container_cleanup BOOLEAN NOT NULL DEFAULT TRUE,
    ADD COLUMN IF NOT EXISTS container_include_stopped BOOLEAN NOT NULL DEFAULT TRUE,
    ADD COLUMN IF NOT EXISTS container_revive_stopped BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN IF NOT EXISTS container_label_enable BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN IF NOT EXISTS container_stop_timeout INT NOT NULL DEFAULT 300
        CHECK (container_stop_timeout BETWEEN 1 AND 3600);
