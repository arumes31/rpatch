-- Refresh token theft revokes the node's access tokens issued before it.
ALTER TABLE node_enrollments ADD COLUMN IF NOT EXISTS tokens_valid_after TIMESTAMP WITH TIME ZONE;
