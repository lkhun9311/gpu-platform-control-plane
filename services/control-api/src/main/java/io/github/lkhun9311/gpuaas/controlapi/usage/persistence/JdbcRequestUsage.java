package io.github.lkhun9311.gpuaas.controlapi.usage.persistence;

import io.github.lkhun9311.gpuaas.controlapi.config.ControlApiProperties;
import io.github.lkhun9311.gpuaas.controlapi.usage.port.RequestUsageQuery;
import java.time.OffsetDateTime;
import java.util.ArrayList;
import java.util.List;
import org.springframework.jdbc.core.simple.JdbcClient;
import org.springframework.stereotype.Repository;

/** The Postgres side of {@link RequestUsageQuery}. */
@Repository
public class JdbcRequestUsage implements RequestUsageQuery {

    // A caller chooses the request id, so nothing bounds how many rows share one.
    static final int MOST = 100;

    private final JdbcClient jdbc;
    private final ControlApiProperties props;

    public JdbcRequestUsage(JdbcClient jdbc, ControlApiProperties props) {
        this.jdbc = jdbc;
        this.props = props;
    }

    @Override
    public RequestUsage byRequest(String requestId) {
        // The marks are read before the rows, for the reason TenantUsageQuery.markedUsage gives.
        List<SourceState> sources = new ArrayList<>();
        for (ControlApiProperties.Source s : props.usage().sources()) {
            OffsetDateTime mark = jdbc.sql("SELECT caught_up_at FROM ingest_cursors WHERE source = ? AND caught_up_at IS NOT NULL")
                    .param(s.name()).query(OffsetDateTime.class).optional().orElse(null);
            List<Gap> gaps = jdbc.sql("SELECT from_at, to_at, reason FROM ingest_gaps WHERE source = ? ORDER BY from_at")
                    .param(s.name())
                    .query((rs, i) -> new Gap(rs.getObject(1, OffsetDateTime.class),
                            rs.getObject(2, OffsetDateTime.class), rs.getString(3)))
                    .list();
            sources.add(new SourceState(s.name(), mark, gaps));
        }
        List<Entry> rows = jdbc.sql("""
                SELECT entry_id, source, tenant_id, model, status, outcome, cut_short, accuracy, input_tokens,
                    output_tokens, cost_usd, started_at, ended_at, trace_id
                FROM usage_ledger WHERE request_id = ? ORDER BY started_at, entry_id LIMIT ?""")
                .params(requestId, MOST + 1)
                .query((rs, i) -> new Entry(rs.getString(1), rs.getString(2), rs.getString(3), rs.getString(4),
                        rs.getInt(5), rs.getString(6), rs.getString(7), rs.getString(8), rs.getLong(9),
                        rs.getLong(10), rs.getBigDecimal(11), rs.getObject(12, OffsetDateTime.class),
                        rs.getObject(13, OffsetDateTime.class), rs.getString(14)))
                .list();
        boolean more = rows.size() > MOST;
        return new RequestUsage(requestId, more ? rows.subList(0, MOST) : rows, more, sources);
    }
}
