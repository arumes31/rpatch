ALTER TABLE settings
    DROP COLUMN IF EXISTS container_cleanup,
    DROP COLUMN IF EXISTS container_include_stopped,
    DROP COLUMN IF EXISTS container_revive_stopped,
    DROP COLUMN IF EXISTS container_label_enable,
    DROP COLUMN IF EXISTS container_stop_timeout;
ALTER TABLE nodes
    DROP COLUMN IF EXISTS container_mode,
    DROP COLUMN IF EXISTS container_schedule_id,
    DROP COLUMN IF EXISTS containers_pending,
    DROP COLUMN IF EXISTS containers_checked_at,
    DROP COLUMN IF EXISTS containers_updated_at;
DELETE FROM patch_schedules WHERE kind = 'containers';
ALTER TABLE patch_schedules DROP COLUMN IF EXISTS kind;
