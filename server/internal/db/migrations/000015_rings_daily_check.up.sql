-- Rings: a host schedule may run only after another one succeeded that day.
ALTER TABLE patch_schedules
    ADD COLUMN IF NOT EXISTS after_schedule_id INT REFERENCES patch_schedules(id) ON DELETE SET NULL,
    ADD COLUMN IF NOT EXISTS last_run_failed INT NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS blocked_date DATE,
    ADD COLUMN IF NOT EXISTS check_date DATE;

-- Daily update check of every host schedule.
ALTER TABLE settings
    ADD COLUMN IF NOT EXISTS daily_check BOOLEAN NOT NULL DEFAULT TRUE,
    ADD COLUMN IF NOT EXISTS daily_check_time TIME NOT NULL DEFAULT '12:00';
