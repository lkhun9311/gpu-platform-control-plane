-- One request id is looked up when a failed request is explained, and without this the ledger is read end to end.
-- It is not unique: a client that retries with the same id was served twice.
CREATE INDEX usage_ledger_request ON usage_ledger (request_id);
