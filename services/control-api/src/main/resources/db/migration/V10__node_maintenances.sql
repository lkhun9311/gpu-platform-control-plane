-- A GPU node taken out of service for planned work; docs/superpowers/specs/2027-01-02-node-maintenance-design.md.
-- The row is what is wanted and how far it got, and a loop in every replica makes the cluster match it.
CREATE TABLE node_maintenances (
    id              UUID PRIMARY KEY,
    idempotency_key TEXT NOT NULL UNIQUE CHECK (length(idempotency_key) BETWEEN 1 AND 200),
    node_name       TEXT NOT NULL CHECK (length(node_name) BETWEEN 1 AND 253),
    -- A node made again under the same name has another uid, and nothing decided here is about that one.
    node_uid        TEXT NOT NULL CHECK (length(node_uid) > 0),
    expected_gpus   BIGINT NOT NULL CHECK (expected_gpus > 0),
    -- Whether the caller gave the number, so that a repeated request can be compared with what was asked.
    gpus_given      BOOLEAN NOT NULL,
    reason          TEXT NOT NULL CHECK (length(reason) BETWEEN 1 AND 500),
    phase           TEXT NOT NULL CHECK (phase IN ('REQUESTED', 'BLOCKING', 'DRAINING', 'IN_MAINTENANCE', 'VERIFYING',
                        'RETURNING', 'RETURNED', 'CANCELLING', 'CANCELLED', 'ABANDONED')),
    -- What keeps the maintenance in its phase, in words, or empty.
    blocked_by      TEXT NOT NULL DEFAULT '',
    -- Since when every check of the return has held, or null while one does not.
    checks_since    TIMESTAMPTZ,
    -- When they were last looked at, because nobody knows what held while no replica ran.
    checks_at       TIMESTAMPTZ,
    version         BIGINT NOT NULL DEFAULT 1,
    requested_by    TEXT NOT NULL,
    requested_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    phase_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK (checks_since IS NULL OR phase IN ('VERIFYING', 'RETURNING', 'RETURNED'))
);

-- Two requests for one node that arrive together cannot both be open, whatever the code in front of this checks.
CREATE UNIQUE INDEX node_maintenances_open ON node_maintenances (node_name)
    WHERE phase NOT IN ('RETURNED', 'CANCELLED', 'ABANDONED');
CREATE INDEX node_maintenances_requested ON node_maintenances (requested_at);

-- One row per transition, written with it, so the time a node spent in each phase can be read afterwards.
CREATE TABLE node_maintenance_steps (
    id             BIGSERIAL PRIMARY KEY,
    maintenance_id UUID NOT NULL REFERENCES node_maintenances (id),
    at             TIMESTAMPTZ NOT NULL DEFAULT now(),
    phase          TEXT NOT NULL,
    note           TEXT NOT NULL DEFAULT ''
);
CREATE INDEX node_maintenance_steps_of ON node_maintenance_steps (maintenance_id, id);
CREATE TRIGGER node_maintenance_steps_append_only BEFORE UPDATE OR DELETE ON node_maintenance_steps
    FOR EACH ROW EXECUTE FUNCTION refuse_rewrite();
CREATE TRIGGER node_maintenance_steps_no_truncate BEFORE TRUNCATE ON node_maintenance_steps
    FOR EACH STATEMENT EXECUTE FUNCTION refuse_rewrite();
