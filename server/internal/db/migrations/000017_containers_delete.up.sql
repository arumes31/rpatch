-- Containers excluded in rpatch, per node and container name.
CREATE TABLE IF NOT EXISTS container_exclusions (
    node_id VARCHAR(50) NOT NULL REFERENCES nodes(mac_address) ON DELETE CASCADE,
    name VARCHAR(128) NOT NULL,
    PRIMARY KEY (node_id, name)
);

-- "Keep old images" (0-5) replaces "remove old images".
ALTER TABLE settings ADD COLUMN IF NOT EXISTS container_keep_images INT NOT NULL DEFAULT 1
    CHECK (container_keep_images BETWEEN 0 AND 5);
UPDATE settings SET container_keep_images = CASE WHEN container_cleanup THEN 1 ELSE 5 END;
ALTER TABLE settings DROP COLUMN IF EXISTS container_cleanup;

-- Jobs outlive a deleted node; the hostname is copied here when it goes.
ALTER TABLE jobs ADD COLUMN IF NOT EXISTS hostname VARCHAR(255);
