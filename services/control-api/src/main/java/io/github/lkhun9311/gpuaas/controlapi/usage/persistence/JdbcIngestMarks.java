package io.github.lkhun9311.gpuaas.controlapi.usage.persistence;

import io.github.lkhun9311.gpuaas.controlapi.usage.UsageGap;
import io.github.lkhun9311.gpuaas.controlapi.usage.port.IngestMarks;
import java.sql.ResultSet;
import java.sql.SQLException;
import java.time.OffsetDateTime;
import java.util.List;
import java.util.Optional;
import java.util.OptionalLong;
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
    public boolean claimSource(String source, String ledgerId) {
        return jdbc.sql("""
                INSERT INTO ingest_cursors (source, ledger_id, last_seq, resets, updated_at) VALUES (?, ?, 0, 0, now())
                ON CONFLICT (source) DO NOTHING""")
                .params(source, ledgerId)
                .update() == 1;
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
        // A gap left open by a replaced file closes at the first mark the new file gives: from then on it vouches again.
        // It closes no earlier than this database's clock either, because a new process whose clock is behind the old
        // one's would otherwise close it below rows the old process lost.
        jdbc.sql("""
                UPDATE ingest_gaps SET to_at = GREATEST(from_at, CAST(? AS timestamptz), now())
                WHERE source = ? AND to_at IS NULL""")
                .params(watermark, source)
                .update();
    }

    @Override
    public void forgetMark(String source) {
        jdbc.sql("UPDATE ingest_cursors SET caught_up_at = NULL WHERE source = ?").param(source).update();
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

    @Override
    public Optional<OffsetDateTime> caughtUp(String source) {
        return jdbc.sql("SELECT caught_up_at FROM ingest_cursors WHERE source = ?")
                .param(source)
                .query((rs, i) -> Optional.ofNullable(rs.getObject(1, OffsetDateTime.class)))
                .optional()
                .flatMap(o -> o);
    }

    @Override
    public void recordGap(String source, String key, OffsetDateTime from, OffsetDateTime to, Long records, String reason) {
        // Kept once by key: the gateway sends every loss row on every page, and a repeat must not move a gap's bounds.
        jdbc.sql("""
                INSERT INTO ingest_gaps (source, gap_key, from_at, to_at, records, reason) VALUES (?, ?, ?, ?, ?, ?)
                ON CONFLICT (source, gap_key) DO NOTHING""")
                .params(source, key, from, to, records, reason)
                .update();
    }

    @Override
    public OptionalLong lossesRecordedThrough(String source, String ledgerId) {
        // A loss row's key is "<ledgerId>:<id>"; the other gaps' keys start with a word and a colon, never a ledger id.
        Optional<Long> max = jdbc.sql("""
                SELECT MAX(CAST(substr(gap_key, length(?) + 2) AS BIGINT)) FROM ingest_gaps
                WHERE source = ? AND left(gap_key, length(?) + 1) = ? || ':'""")
                .params(ledgerId, source, ledgerId, ledgerId)
                .query((rs, i) -> Optional.ofNullable(rs.getObject(1, Long.class)))
                .single();
        return max.map(OptionalLong::of).orElse(OptionalLong.empty());
    }

    @Override
    public Optional<OffsetDateTime> gapStart(List<String> sources, OffsetDateTime from, OffsetDateTime to) {
        if (sources.isEmpty()) {
            return Optional.empty();
        }
        // Half-open on both sides: a gap ending exactly at the window's start, or starting at its end, misses it.
        // One of no length still counts where it starts: see UsageGap.
        // MIN over no rows is NULL, which the row mapper hands back wrapped rather than as a missing row.
        return jdbc.sql("""
                        SELECT MIN(from_at) FROM ingest_gaps
                        WHERE source = ANY(?) AND from_at < ? AND (to_at IS NULL OR to_at > ? OR from_at >= ?)""")
                .params(sources.toArray(String[]::new), to, from, from)
                .query((rs, i) -> Optional.ofNullable(rs.getObject(1, OffsetDateTime.class)))
                .single();
    }

    @Override
    public List<UsageGap> gaps(List<String> sources, OffsetDateTime from, OffsetDateTime to) {
        return jdbc.sql("""
                        SELECT source, gap_key, from_at, to_at, records, reason FROM ingest_gaps
                        WHERE source = ANY(?) AND from_at < ? AND (to_at IS NULL OR to_at > ? OR from_at >= ?)
                        ORDER BY from_at, source, gap_key""")
                .params(sources.toArray(String[]::new), to, from, from)
                .query(JdbcIngestMarks::gap)
                .list();
    }

    @Override
    public Optional<UsageGap> gap(String source, String key) {
        return jdbc.sql("SELECT source, gap_key, from_at, to_at, records, reason FROM ingest_gaps WHERE source = ? AND gap_key = ?")
                .params(source, key)
                .query(JdbcIngestMarks::gap)
                .optional();
    }

    private static UsageGap gap(ResultSet rs, int row) throws SQLException {
        return new UsageGap(rs.getString(1), rs.getString(2), rs.getObject(3, OffsetDateTime.class),
                rs.getObject(4, OffsetDateTime.class), (Long) rs.getObject(5), rs.getString(6));
    }
}
