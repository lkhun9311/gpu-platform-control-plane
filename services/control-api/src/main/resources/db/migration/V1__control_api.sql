-- Tenants are named by a slug, because the gateway's key Secret and its usage ledger already name them that way.
CREATE TABLE tenants (
    id           TEXT PRIMARY KEY CHECK (id ~ '^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$'),
    display_name TEXT NOT NULL CHECK (length(display_name) BETWEEN 1 AND 200),
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    created_by   TEXT NOT NULL
);

-- An API key is stored only as the SHA-256 of its secret; the secret itself is shown once, at issue.
-- version counts the key's own state changes, so a reader can tell which state of the key it saw.
CREATE TABLE api_keys (
    id          UUID PRIMARY KEY,
    tenant_id   TEXT NOT NULL REFERENCES tenants (id),
    key_hash    TEXT NOT NULL UNIQUE CHECK (key_hash ~ '^[0-9a-f]{64}$'),
    key_prefix  TEXT NOT NULL,
    scopes      TEXT[] NOT NULL CHECK (cardinality(scopes) > 0),
    version     INTEGER NOT NULL DEFAULT 1 CHECK (version > 0),
    status      TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'revoked')),
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    created_by  TEXT NOT NULL,
    revoked_at  TIMESTAMPTZ,
    revoked_by  TEXT,
    CHECK ((status = 'revoked') = (revoked_at IS NOT NULL))
);
CREATE INDEX api_keys_tenant ON api_keys (tenant_id);

-- One row: the version of the key set, bumped in the same transaction as every key change.
-- published_version is the highest version written to the gateway's Secret, so a lag between the two is visible.
CREATE TABLE key_snapshot_state (
    id                INTEGER PRIMARY KEY CHECK (id = 1),
    version           BIGINT NOT NULL,
    published_version BIGINT NOT NULL,
    published_at      TIMESTAMPTZ
);
INSERT INTO key_snapshot_state (id, version, published_version) VALUES (1, 0, 0);

-- The usage ledger is a copy of the gateway ledgers' rows, keyed by the entry id the gateway minted per handling.
-- The gateway's entry id, not the caller's request id, is the idempotency key: a client that retries with the same
-- request id was served twice, and keying on it would drop the second serving.
CREATE TABLE usage_ledger (
    entry_id       TEXT PRIMARY KEY CHECK (length(entry_id) > 0),
    source         TEXT NOT NULL,
    ledger_id      TEXT NOT NULL,
    seq            BIGINT NOT NULL,
    request_id     TEXT NOT NULL,
    tenant_id      TEXT NOT NULL,
    model          TEXT NOT NULL,
    status         INTEGER NOT NULL,
    outcome        TEXT NOT NULL,
    cut_short      TEXT NOT NULL,
    accuracy       TEXT NOT NULL,
    input_tokens   BIGINT NOT NULL CHECK (input_tokens >= 0),
    output_tokens  BIGINT NOT NULL CHECK (output_tokens >= 0),
    content_events BIGINT NOT NULL CHECK (content_events >= 0),
    cost_usd       NUMERIC(20, 12),
    price_source   TEXT NOT NULL,
    started_at     TIMESTAMPTZ NOT NULL,
    ended_at       TIMESTAMPTZ NOT NULL,
    ingested_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX usage_ledger_tenant_ended ON usage_ledger (tenant_id, ended_at);
CREATE INDEX usage_ledger_source_ended ON usage_ledger (source, ended_at);

-- A second copy of an entry that disagrees with the first is kept here rather than overwriting it, so the ledger stays
-- append-only and the disagreement is visible to reconciliation.
CREATE TABLE usage_conflicts (
    id          BIGSERIAL PRIMARY KEY,
    entry_id    TEXT NOT NULL,
    source      TEXT NOT NULL,
    received    JSONB NOT NULL,
    detected_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Where each gateway ledger was read up to; it moves in the same transaction as the rows it covers.
CREATE TABLE ingest_cursors (
    source     TEXT PRIMARY KEY,
    ledger_id  TEXT NOT NULL,
    last_seq   BIGINT NOT NULL CHECK (last_seq >= 0),
    resets     INTEGER NOT NULL DEFAULT 0,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE audit_log (
    id          BIGSERIAL PRIMARY KEY,
    at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    actor       TEXT NOT NULL,
    actor_role  TEXT NOT NULL,
    action      TEXT NOT NULL,
    tenant_id   TEXT,
    target_type TEXT NOT NULL,
    target_id   TEXT NOT NULL,
    detail      JSONB NOT NULL DEFAULT '{}'::jsonb
);
CREATE INDEX audit_log_tenant_at ON audit_log (tenant_id, at);

-- The ledger and the audit log are append-only in the database itself, so no code path, including a future one, can
-- rewrite what was recorded.
CREATE FUNCTION refuse_rewrite() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION '% is append-only', TG_TABLE_NAME;
END;
$$;
CREATE TRIGGER usage_ledger_append_only BEFORE UPDATE OR DELETE ON usage_ledger
    FOR EACH ROW EXECUTE FUNCTION refuse_rewrite();
CREATE TRIGGER audit_log_append_only BEFORE UPDATE OR DELETE ON audit_log
    FOR EACH ROW EXECUTE FUNCTION refuse_rewrite();
CREATE TRIGGER usage_ledger_no_truncate BEFORE TRUNCATE ON usage_ledger
    FOR EACH STATEMENT EXECUTE FUNCTION refuse_rewrite();
CREATE TRIGGER audit_log_no_truncate BEFORE TRUNCATE ON audit_log
    FOR EACH STATEMENT EXECUTE FUNCTION refuse_rewrite();
