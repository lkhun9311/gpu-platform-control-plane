package io.github.lkhun9311.gpuaas.controlapi.usage.persistence;

import io.github.lkhun9311.gpuaas.controlapi.config.ControlApiProperties;
import io.github.lkhun9311.gpuaas.controlapi.usage.port.RequestUsageQuery;
import java.time.OffsetDateTime;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.LinkedHashSet;
import java.util.List;
import java.util.Set;
import org.springframework.jdbc.core.simple.JdbcClient;
import org.springframework.stereotype.Repository;
import org.springframework.transaction.annotation.Isolation;
import org.springframework.transaction.annotation.Transactional;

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

    /** One snapshot, so that a replica recorded during the read is not left out beside marks that moved after it. */
    @Override
    @Transactional(readOnly = true, isolation = Isolation.REPEATABLE_READ)
    public RequestUsage byRequest(String tenant, String requestId, String entryId) {
        List<SourceState> sources = new ArrayList<>();
        for (String name : known()) {
            sources.add(state(name));
        }
        List<Entry> rows = jdbc.sql("""
                SELECT entry_id, source, tenant_id, model, status, outcome, cut_short, accuracy, input_tokens,
                    output_tokens, cost_usd, started_at, ended_at, trace_id, cached_input_tokens
                FROM usage_ledger WHERE request_id = ? AND (CAST(? AS text) IS NULL OR tenant_id = ?)
                    AND (CAST(? AS text) IS NULL OR entry_id = ?) ORDER BY started_at, entry_id LIMIT ?""")
                .params(Arrays.asList(requestId, tenant, tenant, entryId, entryId, MOST + 1))
                .query((rs, i) -> new Entry(rs.getString(1), rs.getString(2), rs.getString(3), rs.getString(4),
                        rs.getInt(5), rs.getString(6), rs.getString(7), rs.getString(8), rs.getLong(9),
                        rs.getLong(10), rs.getBigDecimal(11), rs.getObject(12, OffsetDateTime.class),
                        rs.getObject(13, OffsetDateTime.class), rs.getString(14), rs.getObject(15, Long.class)))
                .list();
        boolean more = rows.size() > MOST;
        List<Entry> sent = more ? rows.subList(0, MOST) : rows;
        // A row whose source has neither a cursor nor a gap still has to say that nothing vouches for its source.
        sent.stream().map(Entry::source).distinct()
                .filter(name -> sources.stream().noneMatch(s -> s.source().equals(name)))
                .toList().forEach(name -> sources.add(state(name)));
        return new RequestUsage(requestId, sent, more, sources);
    }

    /**
     * Every source the ledger was ever told of, and not only the ones still configured.
     * A gateway taken out of the configuration leaves its rows and its gaps, and a gap nobody names reads as none.
     */
    private Set<String> known() {
        Set<String> names = new LinkedHashSet<>();
        props.usage().sources().forEach(s -> names.add(s.name()));
        names.addAll(jdbc.sql("SELECT source FROM ingest_cursors UNION SELECT source FROM ingest_gaps UNION SELECT source FROM usage_sources ORDER BY source")
                .query(String.class).list());
        return names;
    }

    private SourceState state(String source) {
        OffsetDateTime mark = jdbc.sql("SELECT caught_up_at FROM ingest_cursors WHERE source = ? AND caught_up_at IS NOT NULL")
                .param(source).query(OffsetDateTime.class).optional().orElse(null);
        List<Gap> gaps = jdbc.sql("SELECT from_at, to_at, reason FROM ingest_gaps WHERE source = ? ORDER BY from_at")
                .param(source)
                .query((rs, i) -> new Gap(rs.getObject(1, OffsetDateTime.class),
                        rs.getObject(2, OffsetDateTime.class), rs.getString(3)))
                .list();
        return new SourceState(source, mark, gaps);
    }
}
