package io.github.lkhun9311.gpuaas.controlapi.usage.persistence;

import io.github.lkhun9311.gpuaas.controlapi.usage.port.SourceRegistry;
import java.sql.ResultSet;
import java.sql.SQLException;
import java.time.OffsetDateTime;
import java.util.List;
import java.util.Optional;
import org.springframework.jdbc.core.simple.JdbcClient;
import org.springframework.stereotype.Repository;

/** The Postgres side of {@link SourceRegistry}, on usage_sources beside the cursor and the gaps of each source. */
@Repository
public class JdbcSourceRegistry implements SourceRegistry {

    private static final String ENTRY = """
            SELECT s.source, s.stopped_at, (SELECT caught_up_at FROM ingest_cursors c WHERE c.source = s.source),
                (SELECT MAX(ended_at) FROM usage_ledger l WHERE l.source = s.source)
            FROM usage_sources s""";

    private final JdbcClient jdbc;

    public JdbcSourceRegistry(JdbcClient jdbc) {
        this.jdbc = jdbc;
    }

    @Override
    public void meet(String source) {
        jdbc.sql("""
                INSERT INTO usage_sources (source) VALUES (?)
                ON CONFLICT (source) DO UPDATE SET stopped_at = NULL WHERE usage_sources.stopped_at IS NOT NULL""")
                .param(source)
                .update();
    }

    @Override
    public List<Entry> all() {
        return jdbc.sql(ENTRY + " ORDER BY s.source").query(JdbcSourceRegistry::entry).list();
    }

    @Override
    public Optional<Entry> lock(String source) {
        // The cursor's row is the one a page is written under, so the mark read after it is locked cannot move.
        jdbc.sql("SELECT 1 FROM usage_sources WHERE source = ? FOR UPDATE").param(source).query(Integer.class).optional();
        jdbc.sql("SELECT 1 FROM ingest_cursors WHERE source = ? FOR UPDATE").param(source).query(Integer.class).optional();
        return jdbc.sql(ENTRY + " WHERE s.source = ?").param(source).query(JdbcSourceRegistry::entry).optional();
    }

    @Override
    public boolean isRetired(String source) {
        // The same row lock() takes first, so a page and a retirement of one source follow each other in one order.
        return jdbc.sql("SELECT stopped_at IS NOT NULL FROM usage_sources WHERE source = ? FOR SHARE")
                .param(source)
                .query(Boolean.class)
                .optional()
                .orElse(false);
    }

    @Override
    public void retire(String source, OffsetDateTime stoppedAt) {
        // A gap still open began at the last mark or before it, so once it is closed it covers what a new one would.
        int closed = jdbc.sql("UPDATE ingest_gaps SET to_at = GREATEST(from_at, CAST(? AS timestamptz)) WHERE source = ? AND to_at IS NULL")
                .params(stoppedAt, source)
                .update();
        if (closed == 0) {
            // The key carries the time, so a source that came back and stopped again gets a gap of its own.
            jdbc.sql("""
                    INSERT INTO ingest_gaps (source, gap_key, from_at, to_at, reason)
                    SELECT s.source, 'retired:' || to_char(s.at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'), s.mark, s.at,
                        'the replica was removed, and rows it wrote after it was last read to its end were not read'
                    FROM (SELECT CAST(? AS text) AS source, CAST(? AS timestamptz) AS at,
                            COALESCE((SELECT caught_up_at FROM ingest_cursors WHERE source = ?), 'epoch') AS mark) s
                    WHERE s.mark < s.at
                    ON CONFLICT (source, gap_key) DO NOTHING""")
                    .params(source, stoppedAt, source)
                    .update();
        }
        jdbc.sql("UPDATE usage_sources SET stopped_at = ? WHERE source = ?").params(stoppedAt, source).update();
    }

    private static Entry entry(ResultSet rs, int row) throws SQLException {
        return new Entry(rs.getString(1), rs.getObject(2, OffsetDateTime.class), rs.getObject(3, OffsetDateTime.class),
                rs.getObject(4, OffsetDateTime.class));
    }
}
