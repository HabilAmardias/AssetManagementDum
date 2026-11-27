CREATE TABLE companies (
    id text PRIMARY KEY,
    name text NOT NULL,
    login_limit integer NOT NULL DEFAULT 5,
    lock_minutes integer NOT NULL DEFAULT 15,
    password_min integer NOT NULL DEFAULT 15,
    password_months integer NOT NULL DEFAULT 3,
    retention_days integer NOT NULL DEFAULT 365,
    blocked text NOT NULL DEFAULT '',
    policy_version bigint NOT NULL DEFAULT 1
);
CREATE TABLE users (
    id text PRIMARY KEY,
    company_id text NOT NULL REFERENCES companies(id),
    username text NOT NULL UNIQUE,
    name text NOT NULL,
    staff_ref text NOT NULL,
    roles integer NOT NULL CHECK (roles BETWEEN 0 AND 15),
    verifier bytea NOT NULL,
    password_changed timestamptz NOT NULL,
    force_change boolean NOT NULL DEFAULT true,
    temporary_used boolean NOT NULL DEFAULT false,
    deleted_at timestamptz,
    failures integer NOT NULL DEFAULT 0,
    lock_until timestamptz,
    UNIQUE (company_id, id),
    UNIQUE (company_id, staff_ref)
);
CREATE TABLE sessions (
    token_hash bytea PRIMARY KEY,
    user_id text NOT NULL REFERENCES users(id),
    expires_at timestamptz NOT NULL
);
CREATE INDEX sessions_user ON sessions(user_id);
CREATE INDEX sessions_expiry ON sessions(expires_at);
CREATE TABLE assets (
    id text PRIMARY KEY,
    company_id text NOT NULL REFERENCES companies(id),
    tag text NOT NULL,
    name text NOT NULL,
    category text NOT NULL,
    status text NOT NULL CHECK (status IN ('In use','In storage','Under repair')),
    location text NOT NULL,
    version bigint NOT NULL CHECK (version > 0),
    removed_at timestamptz,
    UNIQUE (company_id, id)
);
CREATE UNIQUE INDEX unique_live_asset_tag ON assets(company_id, tag) WHERE removed_at IS NULL;
CREATE INDEX live_asset_list ON assets(company_id, name, id) WHERE removed_at IS NULL;
CREATE TABLE requests (
    id text PRIMARY KEY,
    company_id text NOT NULL REFERENCES companies(id),
    asset_id text NOT NULL,
    maker_id text NOT NULL,
    operation text NOT NULL CHECK (operation IN ('create','update','delete')),
    base_version bigint NOT NULL,
    before_data jsonb NOT NULL,
    after_data jsonb NOT NULL,
    digest text NOT NULL,
    state text NOT NULL CHECK (state IN ('pending_checker','pending_signer','applied','rejected','invalidated')),
    reason text NOT NULL DEFAULT '',
    submitted_at timestamptz NOT NULL,
    UNIQUE (company_id, id),
    FOREIGN KEY (company_id, maker_id) REFERENCES users(company_id, id)
);
CREATE INDEX requests_list ON requests(company_id, submitted_at DESC, id DESC);
CREATE INDEX requests_queue ON requests(company_id, state, submitted_at DESC, id DESC);
CREATE INDEX requests_maker ON requests(company_id, maker_id, state);
CREATE TABLE decisions (
    company_id text NOT NULL,
    request_id text NOT NULL,
    stage text NOT NULL CHECK (stage IN ('checker','signer')),
    actor_id text NOT NULL,
    decision text NOT NULL CHECK (decision IN ('approve','reject')),
    digest text NOT NULL,
    reason text NOT NULL,
    result_state text NOT NULL,
    decided_at timestamptz NOT NULL,
    PRIMARY KEY (request_id, stage),
    FOREIGN KEY (company_id, request_id) REFERENCES requests(company_id, id),
    FOREIGN KEY (company_id, actor_id) REFERENCES users(company_id, id)
);
CREATE INDEX decisions_actor ON decisions(company_id, actor_id, stage);
CREATE TABLE audit_events (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    company_id text NOT NULL REFERENCES companies(id),
    actor_id text NOT NULL,
    resource_type text NOT NULL,
    resource_id text NOT NULL,
    action text NOT NULL,
    outcome text NOT NULL,
    at timestamptz NOT NULL,
    request_id text NOT NULL DEFAULT '',
    asset_id text NOT NULL DEFAULT '',
    detail jsonb NOT NULL DEFAULT '{}'::jsonb
);
CREATE INDEX audit_company_time ON audit_events(company_id, at DESC, id DESC);
CREATE INDEX audit_request ON audit_events(company_id, request_id, id);
