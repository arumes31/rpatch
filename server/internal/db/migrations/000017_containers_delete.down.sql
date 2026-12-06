ALTER TABLE jobs DROP COLUMN IF EXISTS hostname;
ALTER TABLE settings ADD COLUMN IF NOT EXISTS container_cleanup BOOLEAN NOT NULL DEFAULT TRUE;
UPDATE settings SET container_cleanup = container_keep_images <= 1;
ALTER TABLE settings DROP COLUMN IF EXISTS container_keep_images;
DROP TABLE IF EXISTS container_exclusions;
