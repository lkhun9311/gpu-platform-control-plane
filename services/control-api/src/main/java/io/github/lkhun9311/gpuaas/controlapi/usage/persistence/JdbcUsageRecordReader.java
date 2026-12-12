package io.github.lkhun9311.gpuaas.controlapi.usage.persistence;

import io.github.lkhun9311.gpuaas.controlapi.usage.UsagePosition;
import io.github.lkhun9311.gpuaas.controlapi.usage.UsageRecord;
import io.github.lkhun9311.gpuaas.controlapi.usage.port.UsageRecordReader;
import java.time.OffsetDateTime;
import java.util.List;
import org.springframework.jdbc.core.simple.JdbcClient;
import org.springframework.stereotype.Repository;

/** The Postgres side of {@link UsageRecordReader}, over the same usage_ledger table UsageLedger writes. */
@Repository
public class JdbcUsageRecordReader implements UsageRecordReader {

    private final JdbcClient jdbc;

    public JdbcUsageRecordReader(JdbcClient jdbc) {
        this.jdbc = jdbc;
    }

    @Override
    public List<UsageRecord> records(String tenant, OffsetDateTime from, OffsetDateTime to, UsagePosition after,
            int limit) {
        OffsetDateTime afterEnded = after == null ? null : after.endedAt();
        String afterEntry = after == null ? "" : after.entryId();
        // The row comparison is what makes the cursor exact when several rows share an end time.
        return jdbc.sql("""
                SELECT entry_id, source, request_id, model, status, outcome, accuracy, input_tokens, output_tokens,
                    cost_usd, started_at, ended_at, trace_id
                FROM usage_ledger
                WHERE tenant_id = ? AND ended_at >= ? AND ended_at < ?
                    AND (CAST(? AS timestamptz) IS NULL OR (ended_at, entry_id) > (CAST(? AS timestamptz), ?))
                ORDER BY ended_at, entry_id
                LIMIT ?""")
                .params(tenant, from, to, afterEnded, afterEnded, afterEntry, limit)
                .query((rs, i) -> new UsageRecord(rs.getString(1), rs.getString(2), rs.getString(3), rs.getString(4),
                        rs.getInt(5), rs.getString(6), rs.getString(7), rs.getLong(8), rs.getLong(9),
                        rs.getBigDecimal(10), rs.getObject(11, OffsetDateTime.class),
                        rs.getObject(12, OffsetDateTime.class), rs.getString(13)))
                .list();
    }
}
