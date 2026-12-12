-- How the gateway's meter knew each line's tokens, carried from the control API's ledger.
-- Only engine_final is an exact count: engine_partial is a lower bound, and estimated and unknown carry no token count.
-- NULL is a line whose control API sent no accuracy, or one written before this column existed.
-- It is never treated as exact, and an invoice holding one is not finalized.
ALTER TABLE invoice_lines ADD COLUMN accuracy TEXT
    CHECK (accuracy IN ('engine_final', 'engine_partial', 'estimated', 'unknown'));

-- Only an engine count can carry tokens, so a line that says otherwise is refused rather than stored.
ALTER TABLE invoice_lines ADD CONSTRAINT invoice_lines_tokens_need_an_engine_count
    CHECK (accuracy IS NULL OR accuracy IN ('engine_final', 'engine_partial') OR (input_tokens = 0 AND output_tokens = 0));

COMMENT ON COLUMN invoice_reconciliations.reason IS
    'Why an INCOMPLETE attempt did not compare: the ledger was not shown complete through the window''s end, '
    'or the invoice held lines the engine did not count.';
