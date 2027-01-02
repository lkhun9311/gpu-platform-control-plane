-- How many of a row's input tokens the engine read from its prefix cache.
-- NULL is a row whose engine did not report it, every row copied before this column included; a miss is 0.
-- A column without a default rewrites no row, so the append-only triggers are not reached.
ALTER TABLE usage_ledger ADD COLUMN cached_input_tokens BIGINT
    CHECK (cached_input_tokens BETWEEN 0 AND input_tokens);

-- What a tenant plans to spend in a calendar month, in UTC; a tenant without a row has no budget.
-- It is shown beside what billing charged and stops nothing, so it is here and not in the GPUQuotaPolicy the gateway enforces.
-- Every change is in the audit log, so the row itself is the newest state only.
CREATE TABLE tenant_budgets (
    tenant_id   TEXT PRIMARY KEY REFERENCES tenants (id),
    -- Zero would make every share of it undefined, and no budget is the absence of the row.
    monthly_usd NUMERIC NOT NULL CHECK (monthly_usd > 0 AND monthly_usd <= 1000000000 AND scale(monthly_usd) <= 2),
    set_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);
