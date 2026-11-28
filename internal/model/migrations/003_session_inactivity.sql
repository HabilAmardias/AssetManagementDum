ALTER TABLE sessions ADD COLUMN last_seen_at timestamptz;

-- Earlier releases recorded the absolute expiry, but no activity timestamps.
UPDATE sessions SET last_seen_at = expires_at - INTERVAL '12 hours';

ALTER TABLE sessions ALTER COLUMN last_seen_at SET DEFAULT now(),
    ALTER COLUMN last_seen_at SET NOT NULL;
