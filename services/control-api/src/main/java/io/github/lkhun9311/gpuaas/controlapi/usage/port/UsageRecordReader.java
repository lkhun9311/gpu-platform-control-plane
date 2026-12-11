package io.github.lkhun9311.gpuaas.controlapi.usage.port;

import io.github.lkhun9311.gpuaas.controlapi.usage.UsagePosition;
import io.github.lkhun9311.gpuaas.controlapi.usage.UsageRecord;
import java.time.OffsetDateTime;
import java.util.List;

/**
 * Reads ledger rows a page at a time; the outbound port the usage read arrived with.
 * It is a port, not one more method on UsageLedger, because ArchitectureTest refuses new JDBC in core code and only the
 * existing calls are frozen.
 */
public interface UsageRecordReader {

    /**
     * One page of a tenant's rows that ended in [from, to), ordered by (ended_at, entry_id).
     * The page starts after the given row, a keyset cursor, so a reader paging while rows are appended neither skips
     * nor repeats one that was already there.
     *
     * @param after the position of the last row already read, or null to start at the window's start
     */
    List<UsageRecord> records(String tenant, OffsetDateTime from, OffsetDateTime to, UsagePosition after, int limit);
}
