-- The primary key leads with the window, which someone asking about one entry does not know.
CREATE INDEX invoice_lines_entry ON invoice_lines (tenant_id, entry_id);
