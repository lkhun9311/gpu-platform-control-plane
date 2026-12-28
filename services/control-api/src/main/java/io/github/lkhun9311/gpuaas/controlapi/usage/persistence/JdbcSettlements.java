package io.github.lkhun9311.gpuaas.controlapi.usage.persistence;

import io.github.lkhun9311.gpuaas.controlapi.security.Caller;
import io.github.lkhun9311.gpuaas.controlapi.usage.Settlement;
import io.github.lkhun9311.gpuaas.controlapi.usage.UsageWindow;
import io.github.lkhun9311.gpuaas.controlapi.usage.port.SettleUsageUseCase.Decision;
import io.github.lkhun9311.gpuaas.controlapi.usage.port.Settlements;
import java.sql.ResultSet;
import java.sql.SQLException;
import java.time.OffsetDateTime;
import java.util.List;
import java.util.Optional;
import org.springframework.jdbc.core.simple.JdbcClient;
import org.springframework.stereotype.Repository;

/** The Postgres side of {@link Settlements}. */
@Repository
public class JdbcSettlements implements Settlements {

    private static final String COLUMNS = """
            id, tenant_id, window_from, window_to, source, gap_key, uncounted_requests, adjustment, unit, reason, settled_by,
            settled_at""";

    private final JdbcClient jdbc;

    public JdbcSettlements(JdbcClient jdbc) {
        this.jdbc = jdbc;
    }

    @Override
    public Optional<Settlement> add(Caller by, String tenant, UsageWindow window, Decision d) {
        // A second caller waits here for the first one's commit, and then gets no row.
        return jdbc.sql("""
                INSERT INTO usage_settlements (tenant_id, window_from, window_to, source, gap_key, uncounted_requests,
                    adjustment, unit, reason, settled_by)
                VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT DO NOTHING RETURNING """ + " " + COLUMNS)
                .params(tenant, window.from(), window.to(), d.source(), d.gapKey(), d.uncountedRequests(), d.adjustment(),
                        d.unit(), d.reason(), by.name())
                .query(JdbcSettlements::settlement)
                .optional();
    }

    @Override
    public List<Settlement> of(String tenant, UsageWindow window) {
        // Rounded in the query, a finer window would be answered with the decisions of another one.
        if (!window.isKeptExactly()) {
            return List.of();
        }
        return jdbc.sql("SELECT " + COLUMNS + " FROM usage_settlements"
                        + " WHERE tenant_id = ? AND window_from = ? AND window_to = ? ORDER BY id")
                .params(tenant, window.from(), window.to())
                .query(JdbcSettlements::settlement)
                .list();
    }

    private static Settlement settlement(ResultSet rs, int row) throws SQLException {
        return new Settlement(rs.getLong(1), rs.getString(2), rs.getObject(3, OffsetDateTime.class),
                rs.getObject(4, OffsetDateTime.class), rs.getString(5), rs.getString(6), (Long) rs.getObject(7),
                rs.getBigDecimal(8), rs.getString(9), rs.getString(10), rs.getString(11),
                rs.getObject(12, OffsetDateTime.class));
    }
}
