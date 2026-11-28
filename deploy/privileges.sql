-- Apply as schema owner after migration in a database dedicated to Asset Register.
-- Create and manage the credentials for these two login roles separately.
GRANT USAGE ON SCHEMA public TO asset_runtime, asset_retention;

GRANT SELECT, UPDATE ON companies TO asset_runtime;
GRANT SELECT, INSERT, UPDATE ON users, assets, requests TO asset_runtime;
GRANT SELECT, INSERT, UPDATE ON divisions TO asset_runtime;
GRANT SELECT, INSERT, DELETE ON sessions TO asset_runtime;
GRANT UPDATE (last_seen_at) ON sessions TO asset_runtime;
GRANT SELECT, INSERT ON decisions, audit_events TO asset_runtime;
GRANT USAGE ON SEQUENCE audit_events_id_seq TO asset_runtime;

GRANT SELECT ON companies TO asset_retention;
GRANT SELECT, DELETE ON sessions TO asset_retention;
GRANT SELECT, INSERT, DELETE ON audit_events TO asset_retention;
GRANT USAGE ON SEQUENCE audit_events_id_seq TO asset_retention;
