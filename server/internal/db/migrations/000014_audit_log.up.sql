-- Admin actions, sign-ins and failed sign-ins; kept 30 days.
CREATE TABLE IF NOT EXISTS audit_log (
    id BIGSERIAL PRIMARY KEY,
    at TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT CURRENT_TIMESTAMP,
    actor VARCHAR(8) NOT NULL,
    ip VARCHAR(64) NOT NULL DEFAULT '',
    action VARCHAR(100) NOT NULL,
    target VARCHAR(255) NOT NULL DEFAULT '',
    detail VARCHAR(255) NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_audit_log_at ON audit_log(at);
