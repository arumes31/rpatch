-- One open job per node: Dispatch relies on this index instead of a
-- check-then-insert. Older duplicates are closed first.
UPDATE jobs SET state = 'failed', error = 'superseded: another job was open', finished_at = CURRENT_TIMESTAMP
WHERE state IN ('sent', 'rebooting') AND id NOT IN (
    SELECT DISTINCT ON (node_id) id FROM jobs WHERE state IN ('sent', 'rebooting') ORDER BY node_id, created_at DESC);
CREATE UNIQUE INDEX IF NOT EXISTS idx_jobs_one_open ON jobs(node_id) WHERE state IN ('sent', 'rebooting');

-- Containers updated by a container job, as the agent reports it.
ALTER TABLE jobs ADD COLUMN IF NOT EXISTS containers_updated INT NOT NULL DEFAULT 0;

-- Notification settings (JSON); NULL until they are saved or imported from
-- the environment once.
ALTER TABLE settings ADD COLUMN IF NOT EXISTS notifications JSONB;

-- Tables and columns of the first design that nothing reads or writes.
DROP TABLE IF EXISTS audit_logs;
DROP TABLE IF EXISTS patch_baseline;
DROP TABLE IF EXISTS schedules;
DROP INDEX IF EXISTS idx_nodes_group_id;
ALTER TABLE nodes DROP COLUMN IF EXISTS group_id, DROP COLUMN IF EXISTS hardware_specs, DROP COLUMN IF EXISTS uuid;
DROP TABLE IF EXISTS groups;
