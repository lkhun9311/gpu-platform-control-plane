-- When a pull last read a gateway ledger to its end, as the control API's clock read it just before asking for that
-- last page.
-- Every row the gateway's store held at that moment has been copied, so readers may treat rows that ended before it as
-- complete; NULL means no pull of this source has caught up yet, and nothing may be claimed for it.
ALTER TABLE ingest_cursors ADD COLUMN caught_up_at TIMESTAMPTZ;
