-- Host conditions (offline, disk full, ...) that were seen and notified;
-- a row lives while its condition lasts.
CREATE TABLE IF NOT EXISTS node_conditions (
    node_id VARCHAR(50) NOT NULL,
    event VARCHAR(32) NOT NULL,
    name VARCHAR(255) NOT NULL DEFAULT '',
    first_seen TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT CURRENT_TIMESTAMP,
    notified_at TIMESTAMP WITH TIME ZONE,
    PRIMARY KEY (node_id, event)
);

-- Agent clock minus server clock in seconds at the last heartbeat; NULL for
-- agents that do not send their time.
ALTER TABLE nodes ADD COLUMN IF NOT EXISTS clock_skew INT;
