-- Times are Unix milliseconds, money is whole nano-dollars.

CREATE TABLE IF NOT EXISTS virtual_keys (
    id                  INTEGER PRIMARY KEY,
    name                TEXT    NOT NULL,
    team                TEXT    NOT NULL DEFAULT '',
    key_hash            TEXT    NOT NULL UNIQUE, -- SHA-256 of the secret
    key_prefix          TEXT    NOT NULL,        -- to recognise a key in a list
    allowed_models      TEXT,                    -- JSON array, NULL = all
    rate_limit_rpm      INTEGER NOT NULL,        -- 0 = unlimited
    rate_limit_tpm      INTEGER NOT NULL,        -- 0 = unlimited
    monthly_budget_nusd INTEGER,                 -- NULL = unlimited
    created_at          INTEGER NOT NULL,
    expires_at          INTEGER,
    revoked_at          INTEGER
) STRICT;

CREATE TABLE IF NOT EXISTS request_logs (
    id                INTEGER PRIMARY KEY,
    key_id            INTEGER NOT NULL REFERENCES virtual_keys (id),
    provider          TEXT    NOT NULL,
    model             TEXT    NOT NULL,
    prompt_tokens     INTEGER NOT NULL,
    completion_tokens INTEGER NOT NULL,
    cost_nusd         INTEGER,          -- NULL = the route has no price
    estimated         INTEGER NOT NULL, -- 1 = the provider reported no usage
    cached            INTEGER NOT NULL,
    streamed          INTEGER NOT NULL,
    status_code       INTEGER NOT NULL,
    error             TEXT    NOT NULL,
    requested_at      INTEGER NOT NULL,
    latency_ms        INTEGER NOT NULL
) STRICT;

CREATE INDEX IF NOT EXISTS request_logs_key_time ON request_logs (key_id, requested_at);
