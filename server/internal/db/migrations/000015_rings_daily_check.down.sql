ALTER TABLE settings DROP COLUMN IF EXISTS daily_check, DROP COLUMN IF EXISTS daily_check_time;
ALTER TABLE patch_schedules DROP COLUMN IF EXISTS after_schedule_id, DROP COLUMN IF EXISTS last_run_failed,
    DROP COLUMN IF EXISTS blocked_date, DROP COLUMN IF EXISTS check_date;
