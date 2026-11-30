-- Several patch patch_schedules; every host belongs to one (default: id 1).
CREATE TABLE IF NOT EXISTS patch_schedules (
    id SERIAL PRIMARY KEY,
    name VARCHAR(64) NOT NULL UNIQUE,
    window_start TIME NOT NULL DEFAULT '03:00',
    window_end TIME NOT NULL DEFAULT '05:30',
    timezone TEXT NOT NULL DEFAULT 'Europe/Vienna',
    enabled BOOLEAN NOT NULL DEFAULT TRUE,
    blackout_dates TEXT NOT NULL DEFAULT '',
    last_run_date DATE
);
INSERT INTO patch_schedules (id, name, window_start, window_end, timezone, enabled, blackout_dates, last_run_date)
SELECT 1, 'Default', window_start, window_end, timezone, enabled, blackout_dates, last_run_date FROM settings WHERE id = 1
ON CONFLICT (id) DO NOTHING;
INSERT INTO patch_schedules (id, name) VALUES (1, 'Default') ON CONFLICT DO NOTHING;
SELECT setval(pg_get_serial_sequence('patch_schedules', 'id'), (SELECT MAX(id) FROM patch_schedules));
ALTER TABLE nodes ADD COLUMN IF NOT EXISTS schedule_id INT NOT NULL DEFAULT 1
    REFERENCES patch_schedules(id) ON DELETE SET DEFAULT;
