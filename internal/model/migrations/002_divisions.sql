CREATE TABLE divisions (
    id text PRIMARY KEY,
    company_id text NOT NULL REFERENCES companies(id),
    name text NOT NULL CHECK (char_length(name) BETWEEN 1 AND 100),
    is_default boolean NOT NULL DEFAULT false,
    UNIQUE (company_id, id)
);
CREATE UNIQUE INDEX unique_division_name ON divisions(company_id, lower(name));
CREATE UNIQUE INDEX one_default_division ON divisions(company_id) WHERE is_default;

INSERT INTO divisions(id, company_id, name, is_default)
SELECT replace(gen_random_uuid()::text, '-', ''), id, 'General', true FROM companies;

ALTER TABLE users ADD COLUMN division_id text;
ALTER TABLE assets ADD COLUMN division_id text;
ALTER TABLE requests ADD COLUMN division_id text, ADD COLUMN digest_version smallint NOT NULL DEFAULT 1;
ALTER TABLE audit_events ADD COLUMN division_id text;

UPDATE users u SET division_id=d.id FROM divisions d WHERE d.company_id=u.company_id AND d.is_default;
UPDATE assets a SET division_id=d.id FROM divisions d WHERE d.company_id=a.company_id AND d.is_default;
UPDATE requests r SET division_id=d.id FROM divisions d WHERE d.company_id=r.company_id AND d.is_default;
UPDATE audit_events e SET division_id=d.id FROM divisions d
WHERE d.company_id=e.company_id AND d.is_default AND e.resource_type IN ('asset','request','user');

ALTER TABLE users ALTER COLUMN division_id SET NOT NULL,
    ADD FOREIGN KEY (company_id, division_id) REFERENCES divisions(company_id, id);
ALTER TABLE assets ALTER COLUMN division_id SET NOT NULL,
    ADD FOREIGN KEY (company_id, division_id) REFERENCES divisions(company_id, id);
ALTER TABLE requests ALTER COLUMN division_id SET NOT NULL,
    ALTER COLUMN digest_version SET DEFAULT 2,
    ADD CHECK (digest_version IN (1, 2)),
    ADD FOREIGN KEY (company_id, division_id) REFERENCES divisions(company_id, id);
ALTER TABLE audit_events ADD FOREIGN KEY (company_id, division_id) REFERENCES divisions(company_id, id);

DROP INDEX unique_live_asset_tag;
DROP INDEX live_asset_list;
DROP INDEX requests_list;
DROP INDEX requests_queue;
CREATE UNIQUE INDEX unique_live_asset_tag ON assets(company_id, division_id, tag) WHERE removed_at IS NULL;
CREATE INDEX live_asset_list ON assets(company_id, division_id, name, id) WHERE removed_at IS NULL;
CREATE INDEX requests_list ON requests(company_id, division_id, submitted_at DESC, id DESC);
CREATE INDEX requests_queue ON requests(company_id, division_id, state, submitted_at DESC, id DESC);
CREATE INDEX audit_division_list ON audit_events(company_id, division_id, id DESC);
