package io.github.lkhun9311.gpuaas.controlapi.usage.persistence;

import io.github.lkhun9311.gpuaas.controlapi.usage.port.IngestMarks;
import java.time.OffsetDateTime;
import java.util.List;
import java.util.Optional;
import org.springframework.jdbc.core.simple.JdbcClient;
import org.springframework.stereotype.Repository;

/** The Postgres side of {@link IngestMarks}, on ingest_cursors.caught_up_at beside the cursor it qualifies. */
@Repository
public class JdbcIngestMarks implements IngestMarks {

    private final JdbcClient jdbc;

    public JdbcIngestMarks(JdbcClient jdbc) {
        this.jdbc = jdbc;
    }

    @Override
    public void markCaughtUp(String source, OffsetDateTime watermark) {
        // GREATEST ignores a NULL, so a first mark is written, and a pass that brought an earlier watermark, as after a
        // gateway clock stepped back across a restart, cannot move the mark back.
        jdbc.sql("""
                UPDATE ingest_cursors SET caught_up_at = GREATEST(caught_up_at, CAST(? AS timestamptz))
                WHERE source = ?""")
                .params(watermark, source)
                .update();
    }

    @Override
    public Optional<OffsetDateTime> ingestedThrough(List<String> sources) {
        if (sources.isEmpty()) {
            return Optional.empty();
        }
        // A source with no cursor row or no mark counts as unknown, and one unknown source makes the answer unknown.
        Long known = jdbc.sql("SELECT COUNT(*) FROM ingest_cursors WHERE source = ANY(?) AND caught_up_at IS NOT NULL")
                .param(sources.toArray(String[]::new))
                .query(Long.class)
                .single();
        if (known < sources.stream().distinct().count()) {
            return Optional.empty();
        }
        return Optional.ofNullable(jdbc.sql("SELECT MIN(caught_up_at) FROM ingest_cursors WHERE source = ANY(?)")
                .param(sources.toArray(String[]::new))
                .query((rs, i) -> rs.getObject(1, OffsetDateTime.class))
                .single());
    }
}
