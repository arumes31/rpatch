UPDATE settings SET window_start = s.window_start, window_end = s.window_end, timezone = s.timezone,
    enabled = s.enabled, blackout_dates = s.blackout_dates, last_run_date = s.last_run_date
FROM patch_schedules s WHERE s.id = 1 AND settings.id = 1;
ALTER TABLE nodes DROP COLUMN IF EXISTS schedule_id;
DROP TABLE IF EXISTS patch_schedules;
