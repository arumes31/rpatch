-- Restores the structure of the dropped tables and columns, not their data.
CREATE TABLE IF NOT EXISTS groups (
    id SERIAL PRIMARY KEY,
    name VARCHAR(255) UNIQUE NOT NULL,
    max_parallelism INT DEFAULT 10,
    created_at TIMESTAMP WITH TIME ZONE DEFAULT CURRENT_TIMESTAMP,
    canary_percentage INT DEFAULT 0,
    is_frozen BOOLEAN DEFAULT FALSE,
    maintenance_window_start TIME,
    maintenance_window_end TIME
);
ALTER TABLE nodes
    ADD COLUMN IF NOT EXISTS group_id INT REFERENCES groups(id) ON DELETE SET NULL,
    ADD COLUMN IF NOT EXISTS hardware_specs JSONB,
    ADD COLUMN IF NOT EXISTS uuid UUID UNIQUE NOT NULL DEFAULT gen_random_uuid();
CREATE INDEX IF NOT EXISTS idx_nodes_group_id ON nodes(group_id);
CREATE TABLE IF NOT EXISTS patch_baseline (
    id SERIAL PRIMARY KEY,
    group_id INT REFERENCES groups(id) ON DELETE CASCADE,
    package_name VARCHAR(255) NOT NULL,
    target_version VARCHAR(255) NOT NULL,
    created_at TIMESTAMP WITH TIME ZONE DEFAULT CURRENT_TIMESTAMP,
    UNIQUE(group_id, package_name)
);
CREATE TABLE IF NOT EXISTS schedules (
    id SERIAL PRIMARY KEY,
    group_id INT REFERENCES groups(id) ON DELETE CASCADE,
    cron_expression VARCHAR(100) NOT NULL,
    action VARCHAR(50) NOT NULL,
    created_at TIMESTAMP WITH TIME ZONE DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE IF NOT EXISTS audit_logs (
    id SERIAL,
    job_id VARCHAR(255),
    node_id INT REFERENCES nodes(id) ON DELETE CASCADE,
    action VARCHAR(100) NOT NULL,
    status VARCHAR(50) NOT NULL,
    output TEXT,
    created_at TIMESTAMP WITH TIME ZONE DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (id, created_at)
) PARTITION BY RANGE (created_at);
CREATE TABLE IF NOT EXISTS audit_logs_default PARTITION OF audit_logs DEFAULT;

ALTER TABLE settings DROP COLUMN IF EXISTS notifications;
ALTER TABLE jobs DROP COLUMN IF EXISTS containers_updated;
DROP INDEX IF EXISTS idx_jobs_one_open;
