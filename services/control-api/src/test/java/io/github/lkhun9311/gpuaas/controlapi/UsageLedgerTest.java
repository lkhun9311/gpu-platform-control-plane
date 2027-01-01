package io.github.lkhun9311.gpuaas.controlapi;

import static org.assertj.core.api.Assertions.assertThat;
import static org.assertj.core.api.Assertions.assertThatThrownBy;

import io.github.lkhun9311.gpuaas.controlapi.config.ControlApiProperties;
import io.github.lkhun9311.gpuaas.controlapi.usage.GatewayLedger;
import io.github.lkhun9311.gpuaas.controlapi.usage.GatewayUsageClient;
import io.github.lkhun9311.gpuaas.controlapi.usage.UsageGap;
import io.github.lkhun9311.gpuaas.controlapi.usage.UsageLedger;
import io.github.lkhun9311.gpuaas.controlapi.usage.UsagePageAppender;
import io.github.lkhun9311.gpuaas.controlapi.usage.UsagePuller;
import io.github.lkhun9311.gpuaas.controlapi.usage.UsageSources;
import io.github.lkhun9311.gpuaas.controlapi.usage.UsageWindow;
import io.github.lkhun9311.gpuaas.controlapi.usage.port.CachedInputQuery;
import io.github.lkhun9311.gpuaas.controlapi.usage.port.IngestMarks;
import io.github.lkhun9311.gpuaas.controlapi.usage.port.SourceRegistry;
import java.nio.file.Path;
import java.time.Duration;
import java.time.OffsetDateTime;
import java.time.ZoneOffset;
import java.util.ArrayList;
import java.util.Collections;
import java.util.HashMap;
import java.util.List;
import java.util.Map;
import java.util.Random;
import java.util.Set;
import java.util.UUID;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.api.io.TempDir;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.jdbc.core.simple.JdbcClient;
import org.springframework.transaction.PlatformTransactionManager;
import org.springframework.transaction.support.TransactionTemplate;

/**
 * The ledger's counting guarantees, measured on a real Postgres.
 *
 * <p>Mutation that turns the first test red: drop ON CONFLICT (entry_id) DO NOTHING, so a duplicate either fails the
 * batch or, keyed differently, is summed twice.
 */
class UsageLedgerTest extends PostgresTest {

    static final OffsetDateTime T0 = OffsetDateTime.of(2026, 12, 4, 10, 0, 0, 0, ZoneOffset.UTC);

    @Autowired UsageLedger ledger;
    @Autowired GatewayUsageClient client;
    @Autowired JdbcClient jdbc;
    @Autowired IngestMarks marks;
    @Autowired CachedInputQuery cachedInput;
    @Autowired SourceRegistry registry;
    @Autowired UsagePageAppender appender;
    @Autowired PlatformTransactionManager transactions;
    @TempDir Path tmp;

    /**
     * 2000 distinct requests delivered with 1000 duplicates in a shuffled order and in uneven batches: the totals are
     * the distinct requests' totals exactly.
     */
    @Test
    void duplicatesAndReorderingCountEachRequestOnce() {
        String source = "dup-" + UUID.randomUUID();
        Random rnd = new Random(718);
        List<GatewayLedger.Row> distinct = new ArrayList<>();
        Map<String, long[]> want = new HashMap<>();
        for (int i = 0; i < 2000; i++) {
            String tenant = "dup-t" + (i % 3);
            long in = 1 + rnd.nextInt(4000);
            long out = 1 + rnd.nextInt(800);
            distinct.add(row(i + 1, tenant, in, out, T0.plusSeconds(rnd.nextInt(3600))));
            long[] w = want.computeIfAbsent(tenant, k -> new long[3]);
            w[0]++;
            w[1] += in;
            w[2] += out;
        }
        List<GatewayLedger.Row> stream = new ArrayList<>(distinct);
        for (int i = 0; i < 1000; i++) {
            stream.add(distinct.get(rnd.nextInt(distinct.size())));
        }
        Collections.shuffle(stream, rnd);
        int inserted = 0;
        int duplicates = 0;
        int conflicts = 0;
        for (int i = 0; i < stream.size(); ) {
            int n = Math.min(stream.size() - i, 1 + rnd.nextInt(300));
            UsageLedger.Appended a = ledger.append(source, "L", stream.subList(i, i + n));
            inserted += a.inserted();
            duplicates += a.duplicates();
            conflicts += a.conflicts();
            i += n;
        }
        assertThat(inserted).isEqualTo(2000);
        assertThat(duplicates).isEqualTo(1000);
        assertThat(conflicts).isZero();
        for (var e : want.entrySet()) {
            UsageLedger.Totals got = ledger.totals(e.getKey(), T0.minusHours(1), T0.plusHours(2));
            assertThat(new long[] {got.requests(), got.inputTokens(), got.outputTokens()})
                    .as("double counting for %s", e.getKey())
                    .containsExactly(e.getValue());
        }
    }

    /** A second copy that disagrees is kept aside; the first copy is what totals count. */
    @Test
    void aConflictingCopyIsKeptAsideNotSummed() {
        String source = "conflict-" + UUID.randomUUID();
        GatewayLedger.Row first = row(1, "conf-t", 10, 20, T0);
        GatewayLedger.Row altered = new GatewayLedger.Row(1, first.entryId(), first.requestId(), first.tenant(),
                first.model(), first.status(), first.outcome(), first.cutShort(), first.accuracy(), 10, 999, 0, null,
                "", first.startedAt(), first.endedAt());
        ledger.append(source, "L", List.of(first));
        UsageLedger.Appended a = ledger.append(source, "L", List.of(altered, first));
        assertThat(a.conflicts()).isEqualTo(1);
        assertThat(a.duplicates()).isEqualTo(1);
        assertThat(ledger.totals("conf-t", T0.minusHours(1), T0.plusHours(1)).outputTokens()).isEqualTo(20);
        assertThat(ledger.conflicts(source)).isEqualTo(1);

        // Only the end time moved, which would move the row between reconciliation windows.
        GatewayLedger.Row moved = new GatewayLedger.Row(1, first.entryId(), first.requestId(), first.tenant(),
                first.model(), first.status(), first.outcome(), first.cutShort(), first.accuracy(), 10, 20, 0, null,
                "", first.startedAt(), T0.plusHours(3).toString());
        assertThat(ledger.append(source, "L", List.of(moved)).conflicts()).isEqualTo(1);
    }

    /**
     * The trace id the gateway recorded is stored, a page from an older gateway stores the empty id, and a replay that
     * names another trace is a conflict, because the row would then point at a request it did not record.
     *
     * <p>Mutation that turns this red: drop trace_id from the INSERT or from sameAsStored.
     */
    @Test
    void theTraceIdIsStoredAndPartOfARowsContent() throws Exception {
        String source = "trace-" + UUID.randomUUID();
        String traceId = "4bf92f3577b34da6a3ce929d0e0e4736";
        GatewayLedger.Page page = new com.fasterxml.jackson.databind.ObjectMapper().readValue("""
                {"ledgerId":"L","maxSeq":2,"records":[
                {"seq":1,"entryId":"%s","requestId":"r1","tenant":"tr-t","model":"m","status":200,"outcome":"completed",
                 "cutShort":"","accuracy":"engine_final","inputTokens":1,"outputTokens":2,"contentEvents":0,"costUSD":null,
                 "priceSource":"","startedAt":"2026-12-04T09:59:59Z","endedAt":"2026-12-04T10:00:00Z","traceId":"%s"},
                {"seq":2,"entryId":"%s","requestId":"r2","tenant":"tr-t","model":"m","status":200,"outcome":"completed",
                 "cutShort":"","accuracy":"engine_final","inputTokens":1,"outputTokens":2,"contentEvents":0,"costUSD":null,
                 "priceSource":"","startedAt":"2026-12-04T09:59:59Z","endedAt":"2026-12-04T10:00:00Z"}]}
                """.formatted(UUID.randomUUID(), traceId, UUID.randomUUID()), GatewayLedger.Page.class);
        assertThat(page.records().get(0).traceId()).isEqualTo(traceId);
        assertThat(page.records().get(1).traceId()).isEmpty();
        assertThat(ledger.append(source, "L", page.records()).inserted()).isEqualTo(2);
        assertThat(jdbc.sql("SELECT trace_id FROM usage_ledger WHERE source = ? ORDER BY seq").param(source)
                .query(String.class).list()).containsExactly(traceId, "");

        GatewayLedger.Row first = page.records().get(0);
        GatewayLedger.Row otherTrace = new GatewayLedger.Row(first.seq(), first.entryId(), first.requestId(),
                first.tenant(), first.model(), first.status(), first.outcome(), first.cutShort(), first.accuracy(),
                first.inputTokens(), first.outputTokens(), first.contentEvents(), first.costUSD(), first.priceSource(),
                first.startedAt(), first.endedAt(), "0af7651916cd43dd8448eb211c80319c");
        UsageLedger.Appended a = ledger.append(source, "L", List.of(first, otherTrace));
        assertThat(a.duplicates()).isEqualTo(1);
        assertThat(a.conflicts()).isEqualTo(1);
    }

    private static GatewayLedger.Row cached(GatewayLedger.Row r, Long cached) {
        return new GatewayLedger.Row(r.seq(), r.entryId(), r.requestId(), r.tenant(), r.model(), r.status(), r.outcome(),
                r.cutShort(), r.accuracy(), r.inputTokens(), r.outputTokens(), r.contentEvents(), r.costUSD(),
                r.priceSource(), r.startedAt(), r.endedAt(), r.traceId(), cached);
    }

    /**
     * The hit rate's two sums are of the rows that carry the count alone, and the other rows are counted beside them.
     *
     * <p>Mutations that turn this red: sum every row's input; store 0 for a row without the count.
     */
    @Test
    void theCachedInputIsSummedOverTheRowsThatCarryIt() {
        String tenant = "cache-" + UUID.randomUUID();
        UsageWindow window = new UsageWindow(T0.minusHours(1), T0.plusHours(1));
        ledger.append("cache-src", "L", List.of(row(1, tenant, 1000, 1, T0)));
        assertThat(cachedInput.cachedInput(tenant, window)).isEqualTo(new CachedInputQuery.CachedInput(0, 1, null, null));
        ledger.append("cache-src", "L", List.of(cached(row(2, tenant, 100, 1, T0), 64L), cached(row(3, tenant, 60, 1, T0), 0L),
                cached(row(4, tenant, 7, 1, T0.plusHours(1)), 7L)));
        assertThat(cachedInput.cachedInput(tenant, window)).isEqualTo(new CachedInputQuery.CachedInput(2, 1, 160L, 64L));
        assertThat(ledger.totals(tenant, window.from(), window.to()).inputTokens()).isEqualTo(1160);
    }

    /**
     * A copy that lacks the count came through an older gateway or control API, and no count contradicts nothing.
     *
     * <p>Mutation that turns this red: compare the counts with IS NOT DISTINCT FROM, or not at all.
     */
    @Test
    void onlyTwoDifferentCachedCountsConflict() {
        String source = "cache-conf-" + UUID.randomUUID();
        GatewayLedger.Row silent = row(1, "cache-conf", 100, 1, T0);
        GatewayLedger.Row counted = cached(row(2, "cache-conf", 100, 1, T0), 64L);
        ledger.append(source, "L", List.of(silent, counted));
        UsageLedger.Appended a = ledger.append(source, "L", List.of(cached(silent, 64L), cached(counted, null), counted));
        assertThat(a.duplicates()).isEqualTo(3);
        assertThat(ledger.append(source, "L", List.of(cached(counted, 63L))).conflicts()).isEqualTo(1);
    }

    /** No code path can store a count that would show a hit rate above one. */
    @Test
    void aCachedCountAboveTheInputIsRefusedByTheTable() {
        assertThatThrownBy(() -> ledger.append("cache-bad", "L", List.of(cached(row(1, "cache-bad", 100, 1, T0), 101L))))
                .hasMessageContaining("cached_input_tokens");
    }

    /** The database refuses a trace id that is not 32 lower-case hex digits, whatever code path writes it. */
    @Test
    void aMalformedTraceIdIsRefusedByTheTable() {
        GatewayLedger.Row r = row(1, "trbad-t", 1, 1, T0);
        GatewayLedger.Row bad = new GatewayLedger.Row(r.seq(), r.entryId(), r.requestId(), r.tenant(), r.model(),
                r.status(), r.outcome(), r.cutShort(), r.accuracy(), r.inputTokens(), r.outputTokens(),
                r.contentEvents(), r.costUSD(), r.priceSource(), r.startedAt(), r.endedAt(), "NOT-A-TRACE");
        assertThatThrownBy(() -> ledger.append("trbad-" + UUID.randomUUID(), "L", List.of(bad)))
                .hasMessageContaining("trace_id");
    }

    /** A replay of a row with nanosecond times, as the gateway writes them, is a duplicate and not a conflict. */
    @Test
    void aNanosecondRowReplayedIsADuplicate() {
        String source = "ns-" + UUID.randomUUID();
        GatewayLedger.Row r = new GatewayLedger.Row(1, UUID.randomUUID().toString(), "rid", "ns-t", "m", 200,
                "completed", "", "engine_final", 1, 2, 0, new java.math.BigDecimal("0.000123456789012"), "test",
                "2026-12-04T10:00:00.123456789Z", "2026-12-04T10:00:01.987654321Z");
        ledger.append(source, "L", List.of(r));
        UsageLedger.Appended a = ledger.append(source, "L", List.of(r));
        assertThat(a.duplicates()).isEqualTo(1);
        assertThat(a.conflicts()).isZero();
    }

    /** The database itself refuses a rewrite, whatever code path tries it. */
    @Test
    void ledgerAndAuditAreAppendOnly() {
        ledger.append("ao-" + UUID.randomUUID(), "L", List.of(row(1, "ao-t", 1, 1, T0)));
        // Row triggers fire only on rows, so each table needs one for UPDATE and DELETE to be refused rather than empty.
        jdbc.sql("""
                INSERT INTO audit_log (actor, actor_role, action, target_type, target_id)
                VALUES ('t', 'ADMIN', 'test', 'test', 'test')""").update();
        for (String table : new String[] {"usage_ledger", "audit_log"}) {
            assertThatThrownBy(() -> jdbc.sql("UPDATE " + table + " SET " + (table.equals("usage_ledger")
                            ? "output_tokens = 0" : "actor = 'x'")).update())
                    .hasMessageContaining("append-only");
            assertThatThrownBy(() -> jdbc.sql("DELETE FROM " + table).update()).hasMessageContaining("append-only");
            assertThatThrownBy(() -> jdbc.sql("TRUNCATE " + table).update()).hasMessageContaining("append-only");
        }
    }

    /**
     * Pages served reversed and with every row twice still land each row once, and the cursor still advances.
     */
    @Test
    void scrambledPagesLandEachRowOnce() {
        try (FakeGateway gw = new FakeGateway()) {
            String name = "scr-" + UUID.randomUUID();
            for (int i = 0; i < 1500; i++) {
                gw.add("scr-t", 3, 5, T0.plusSeconds(i));
            }
            gw.scramble = true;
            UsagePuller.Pass p = puller(gw, name, 200).pull(gw.source(name, tmp));
            assertThat(p.inserted()).isEqualTo(1500);
            assertThat(p.duplicates()).isEqualTo(1500);
            assertThat(ledger.totals("scr-t", T0.minusHours(1), T0.plusHours(2)).outputTokens()).isEqualTo(7500);
        }
    }

    /**
     * A pull that dies between pages and a fresh puller (the restart) resume from the committed cursor, and the
     * totals then equal the gateway's.
     */
    @Test
    void aRestartResumesFromTheCursorAndTotalsMatch() {
        try (FakeGateway gw = new FakeGateway()) {
            String name = "rs-" + UUID.randomUUID();
            ControlApiProperties.Source src = gw.source(name, tmp);
            for (int i = 0; i < 950; i++) {
                gw.add("rs-t", 7, 11, T0.plusSeconds(i));
            }
            puller(gw, name, 100).pull(src);
            assertThat(ledger.cursor(name).orElseThrow().lastSeq()).isEqualTo(950);
            for (int i = 0; i < 450; i++) {
                gw.add("rs-t", 7, 11, T0.plusSeconds(1000 + i));
            }
            // Two more pages are served and the third fails, so the pass dies with two pages committed.
            gw.failAfterPages = gw.pageRequests.get() + 2;
            assertThatThrownBy(() -> puller(gw, name, 100).pull(src)).isInstanceOf(RuntimeException.class);
            assertThat(ledger.cursor(name).orElseThrow().lastSeq()).isEqualTo(1150);
            gw.failAfterPages = -1;
            UsagePuller.Pass p = puller(gw, name, 100).pull(src);
            assertThat(p.inserted()).isEqualTo(250);
            assertThat(p.duplicates()).isZero();
            UsageLedger.Totals t = ledger.totals("rs-t", T0.minusHours(1), T0.plusHours(2));
            assertThat(new long[] {t.requests(), t.inputTokens(), t.outputTokens()})
                    .containsExactly(1400, 1400 * 7, 1400 * 11);
        }
    }

    /** A replaced ledger file is read from 0, and rows it shares with the old file are not counted again. */
    @Test
    void aReplacedLedgerIsReadAgainWithoutDoubleCounting() {
        try (FakeGateway gw = new FakeGateway()) {
            String name = "rep-" + UUID.randomUUID();
            ControlApiProperties.Source src = gw.source(name, tmp);
            List<GatewayLedger.Row> old = new ArrayList<>();
            for (int i = 0; i < 300; i++) {
                old.add(gw.add("rep-t", 1, 2, T0.plusSeconds(i)));
            }
            puller(gw, name, 100).pull(src);
            gw.replaceLedger(old.subList(250, 300));
            gw.add("rep-t", 1, 2, T0.plusSeconds(400));
            UsagePuller.Pass p = puller(gw, name, 100).pull(src);
            assertThat(p.resets()).isEqualTo(1);
            assertThat(p.inserted()).isEqualTo(1);
            assertThat(p.duplicates()).isEqualTo(50);
            assertThat(ledger.totals("rep-t", T0.minusHours(1), T0.plusHours(2)).requests()).isEqualTo(301);
            assertThat(ledger.cursor(name).orElseThrow().lastSeq()).isEqualTo(51);
        }
    }

    /**
     * A replaced ledger that has already grown past the old cursor is still a different file, and is read from 0.
     *
     * <p>Mutation that turns this red: drop the ledger-id comparison from the puller's reset check, so only a file
     * shorter than the cursor counts as replaced and the new file's rows below the cursor are never read.
     */
    @Test
    void aReplacedLedgerLongerThanTheCursorIsReadFromZero() {
        try (FakeGateway gw = new FakeGateway()) {
            String name = "grow-" + UUID.randomUUID();
            ControlApiProperties.Source src = gw.source(name, tmp);
            for (int i = 0; i < 300; i++) {
                gw.add("grow-t", 1, 2, T0.plusSeconds(i));
            }
            puller(gw, name, 100).pull(src);
            gw.replaceLedger(List.of());
            for (int i = 0; i < 400; i++) {
                gw.add("grow-t", 1, 2, T0.plusSeconds(1000 + i));
            }
            UsagePuller.Pass p = puller(gw, name, 100).pull(src);
            assertThat(p.resets()).isEqualTo(1);
            assertThat(p.inserted()).isEqualTo(400);
            assertThat(ledger.totals("grow-t", T0.minusHours(1), T0.plusHours(2)).requests()).isEqualTo(700);
        }
    }

    /**
     * A page read from a cursor another reader has since moved writes nothing, so two readers cannot both append it.
     *
     * <p>Mutation that turns this red: skip the cursor comparison in {@code appendPage}.
     */
    @Test
    void aPageFromAStaleCursorIsNotAppended() {
        try (FakeGateway gw = new FakeGateway()) {
            String name = "stale-" + UUID.randomUUID();
            ControlApiProperties.Source src = gw.source(name, tmp);
            for (int i = 0; i < 10; i++) {
                gw.add("stale-t", 1, 2, T0.plusSeconds(i));
            }
            puller(gw, name, 100).pull(src);
            UsageLedger.Cursor now = ledger.cursor(name).orElseThrow();
            UsageLedger.Cursor stale = new UsageLedger.Cursor(name, now.ledgerId(), now.lastSeq() - 5, now.resets());
            GatewayLedger.Page page = new GatewayLedger.Page(now.ledgerId(), 11,
                    List.of(row(11, "stale-t", 1, 2, T0.plusSeconds(500))), null, null, null);

            assertThat(ledger.appendPage(name, stale, page, false)).isEmpty();
            assertThat(ledger.totals("stale-t", T0.minusHours(1), T0.plusHours(2)).requests()).isEqualTo(10);
            assertThat(ledger.cursor(name).orElseThrow()).isEqualTo(now);
        }
    }

    /**
     * The caught-up mark moves only when a pass reads the ledger to its end, to the watermark that last page carried;
     * a pass that fails leaves it, and a later pass with an earlier watermark cannot move it back.
     *
     * <p>Mutation that turns this red: mark the source caught up after every appended page, full or not.
     */
    @Test
    void theCaughtUpMarkMovesOnlyWhenAPassReachesTheLedgersEnd() {
        try (FakeGateway gw = new FakeGateway()) {
            String name = "mark-" + UUID.randomUUID();
            ControlApiProperties.Source src = gw.source(name, tmp);
            List<String> one = List.of(name);
            OffsetDateTime t1 = T0.plusHours(1);
            for (int i = 0; i < 250; i++) {
                gw.add("mark-t", 1, 2, T0.plusSeconds(i));
            }
            assertThat(marks.ingestedThrough(one)).isEmpty();

            puller(gw, name, 100, t1).pull(src);
            assertThat(marks.ingestedThrough(one)).contains(t1);

            // Two full pages are copied and the third request fails, so the pass never sees the ledger's end.
            for (int i = 0; i < 300; i++) {
                gw.add("mark-t", 1, 2, T0.plusSeconds(1000 + i));
            }
            gw.failAfterPages = gw.pageRequests.get() + 2;
            assertThatThrownBy(() -> puller(gw, name, 100, t1.plusHours(1)).pull(src))
                    .isInstanceOf(RuntimeException.class);
            assertThat(ledger.cursor(name).orElseThrow().lastSeq()).isEqualTo(450);
            assertThat(marks.ingestedThrough(one)).contains(t1);

            gw.failAfterPages = -1;
            puller(gw, name, 100, t1.plusHours(2)).pull(src);
            assertThat(marks.ingestedThrough(one)).contains(t1.plusHours(2));
            puller(gw, name, 100, t1).pull(src);
            assertThat(marks.ingestedThrough(one)).contains(t1.plusHours(2));

            // One source that never caught up makes the whole answer unknown, not the other source's mark.
            assertThat(marks.ingestedThrough(List.of(name, "never-" + UUID.randomUUID()))).isEmpty();
        }
    }

    /**
     * A record still queued in the gateway when the pull reads the file to its end lands later with an earlier end time.
     * The mark must not pass it, so a window it belongs to is never reported complete without it; once it is written,
     * the next pull copies it and the mark moves on.
     *
     * <p>Mutation that turns this red: mark the source caught up at this service's own clock instead of the gateway's
     * watermark.
     */
    @Test
    void aRecordStillQueuedInTheGatewayHoldsTheMarkBelowItsEnd() {
        try (FakeGateway gw = new FakeGateway()) {
            String name = "late-" + UUID.randomUUID();
            ControlApiProperties.Source src = gw.source(name, tmp);
            List<String> one = List.of(name);
            OffsetDateTime periodEnd = T0.plusHours(1);
            for (int i = 0; i < 3; i++) {
                gw.add("late-t", 1, 2, T0.plusMinutes(i + 1));
            }
            GatewayLedger.Row late = gw.queue("late-t", 10, 20, T0.plusMinutes(10));

            puller(gw, name, 100, T0.plusHours(2)).pull(src);
            assertThat(ledger.totals("late-t", T0, periodEnd).requests()).isEqualTo(3);
            assertThat(marks.ingestedThrough(one)).contains(T0.plusMinutes(10));
            assertThat(marks.ingestedThrough(one).orElseThrow()).isBefore(periodEnd);

            gw.commitQueued();
            puller(gw, name, 100, T0.plusHours(2)).pull(src);
            assertThat(ledger.totals("late-t", T0, periodEnd).requests()).isEqualTo(4);
            assertThat(jdbc.sql("SELECT count(*) FROM usage_ledger WHERE entry_id = ?").param(late.entryId())
                    .query(Long.class).single()).isEqualTo(1);
            assertThat(marks.ingestedThrough(one)).contains(T0.plusHours(2));
        }
    }

    /**
     * A gateway that sends no watermark, one too old to know the field or one with records of unknown age in its spool,
     * leaves the mark where it was, however far the pull read.
     *
     * <p>Mutation that turns this red: fall back to this service's own clock when the page has no watermark.
     */
    @Test
    void aPageWithoutAWatermarkDoesNotMoveTheMark() {
        try (FakeGateway gw = new FakeGateway()) {
            String name = "nowm-" + UUID.randomUUID();
            ControlApiProperties.Source src = gw.source(name, tmp);
            gw.add("nowm-t", 1, 2, T0.plusMinutes(1));
            UsagePuller p = puller(gw, name, 100, T0.plusHours(2));
            gw.now = null;

            p.pull(src);
            assertThat(ledger.totals("nowm-t", T0, T0.plusHours(1)).requests()).isEqualTo(1);
            assertThat(marks.ingestedThrough(List.of(name))).isEmpty();
        }
    }

    /**
     * A gateway Pod replaced with its volume takes every row it had not yet been read for, and the new file's first
     * watermark soon passes them, so the mark alone would vouch for a window that lost rows.
     * The span from the old mark to the new file's first mark is recorded as a gap, and a window that overlaps it is
     * complete only up to its start.
     *
     * <p>Mutation that turns this red: skip the gap on a reset, and the window reads as complete through the new mark.
     */
    @Test
    void aReplacedLedgerLeavesAGapFromTheOldMarkToTheNewFilesFirstMark() {
        try (FakeGateway gw = new FakeGateway()) {
            String name = "gap-" + UUID.randomUUID();
            ControlApiProperties.Source src = gw.source(name, tmp);
            List<String> one = List.of(name);
            OffsetDateTime t1 = T0.plusHours(1);
            OffsetDateTime t2 = T0.plusHours(2);
            gw.add("gap-t", 1, 2, T0.plusMinutes(1));
            puller(gw, name, 100, t1).pull(src);
            // Rows the old process wrote after that pull, never read, gone with its volume.
            gw.add("gap-t", 1, 2, t1.plusMinutes(5));
            gw.replaceLedger(List.of());
            gw.add("gap-t", 1, 2, t1.plusMinutes(30));
            puller(gw, name, 100, t2).pull(src);

            assertThat(marks.ingestedThrough(one)).contains(t2);
            assertThat(marks.gapStart(one, t1.minusMinutes(10), t1.plusMinutes(10))).contains(t1);
            assertThat(marks.gapStart(one, T0, t1.minusMinutes(1))).isEmpty();
            // The gap closes at the new file's first mark or this database's clock, whichever is later, so only a window
            // after both is clear of it.
            OffsetDateTime later = OffsetDateTime.now(ZoneOffset.UTC).plusHours(1);
            assertThat(marks.gapStart(one, later, later.plusMinutes(10))).isEmpty();
            assertThat(jdbc.sql("SELECT to_at FROM ingest_gaps WHERE source = ? AND gap_key LIKE 'replaced:%'").param(name)
                    .query(OffsetDateTime.class).single()).isAfterOrEqualTo(t2);
        }
    }

    /**
     * A loss row the gateway wrote, after a killed process or records it counted lost, becomes a gap once, however many
     * pages carry it.
     *
     * <p>Mutation that turns this red: ignore the page's losses.
     */
    @Test
    void aLossTheGatewayReportsBecomesOneGap() {
        try (FakeGateway gw = new FakeGateway()) {
            String name = "loss-" + UUID.randomUUID();
            ControlApiProperties.Source src = gw.source(name, tmp);
            List<String> one = List.of(name);
            gw.add("loss-t", 1, 2, T0.plusMinutes(1));
            gw.losses.add(new GatewayLedger.Loss(1, T0.plusMinutes(10).toString(), T0.plusMinutes(12).toString(), -1,
                    "killed"));
            puller(gw, name, 100, T0.plusHours(1)).pull(src);
            puller(gw, name, 100, T0.plusHours(1)).pull(src);

            assertThat(marks.gapStart(one, T0.plusMinutes(11), T0.plusMinutes(20))).contains(T0.plusMinutes(10));
            assertThat(marks.gapStart(one, T0.plusMinutes(12), T0.plusMinutes(20))).isEmpty();
            assertThat(jdbc.sql("SELECT count(*) FROM ingest_gaps WHERE source = ? AND gap_key NOT LIKE 'before:%'").param(name).query(Long.class).single())
                    .isEqualTo(1);
        }
    }

    /**
     * The gateway serves every loss row on every page, so a long-lived file's whole history arrives at each catch-up;
     * only losses not yet recorded are written, or the work of every pull grows with that history.
     *
     * <p>Mutation that turns this red: write every loss of the page at every catch-up.
     */
    @Test
    void eachLossIsWrittenOnceHoweverOftenItIsServed() {
        try (FakeGateway gw = new FakeGateway()) {
            String name = "losses-" + UUID.randomUUID();
            ControlApiProperties.Source src = gw.source(name, tmp);
            java.util.concurrent.atomic.AtomicInteger writes = new java.util.concurrent.atomic.AtomicInteger();
            IngestMarks counting = new IngestMarks() {
                public void markCaughtUp(String source, OffsetDateTime w) { marks.markCaughtUp(source, w); }
                public boolean claimSource(String source, String id) { return marks.claimSource(source, id); }
                public void forgetMark(String source) { marks.forgetMark(source); }
                public java.util.Optional<OffsetDateTime> ingestedThrough(List<String> s) { return marks.ingestedThrough(s); }
                public java.util.Optional<OffsetDateTime> caughtUp(String source) { return marks.caughtUp(source); }
                public java.util.OptionalLong lossesRecordedThrough(String source, String ledgerId) {
                    return marks.lossesRecordedThrough(source, ledgerId);
                }
                public void recordGap(String source, String key, OffsetDateTime from, OffsetDateTime to, Long records,
                        String reason) {
                    if (key.startsWith(gw.ledgerId() + ":")) {
                        writes.incrementAndGet();
                    }
                    marks.recordGap(source, key, from, to, records, reason);
                }
                public java.util.Optional<OffsetDateTime> gapStart(List<String> s, OffsetDateTime f, OffsetDateTime t) {
                    return marks.gapStart(s, f, t);
                }

                public List<UsageGap> gaps(List<String> s, OffsetDateTime f, OffsetDateTime t) { return marks.gaps(s, f, t); }

                public java.util.Optional<UsageGap> gap(String s, String k) { return marks.gap(s, k); }
            };
            gw.add("losses-t", 1, 2, T0.plusMinutes(1));
            for (int i = 1; i <= 3; i++) {
                gw.losses.add(new GatewayLedger.Loss(i, T0.plusMinutes(10 * i).toString(),
                        T0.plusMinutes(10 * i + 1).toString(), 1, "queue full"));
            }
            UsagePuller p = puller(gw, name, 100, T0.plusHours(1), counting);
            p.pull(src);
            p.pull(src);
            assertThat(writes.get()).isEqualTo(3);
            gw.losses.add(new GatewayLedger.Loss(4, T0.plusMinutes(50).toString(), T0.plusMinutes(51).toString(), 1,
                    "queue full"));
            p.pull(src);
            assertThat(writes.get()).isEqualTo(4);
            assertThat(marks.gapStart(List.of(name), T0.plusMinutes(50), T0.plusMinutes(55))).contains(T0.plusMinutes(50));
        }
    }

    /**
     * A source met for the first time may have had an earlier file, replaced before anyone read it, whose rows are gone;
     * the new file can vouch only for time after it was created, so the span before is a gap.
     * A gateway too old to send its creation time vouches for nothing before the first mark.
     *
     * <p>Mutation that turns this red: record no gap on first contact.
     */
    @Test
    void aFirstContactCannotVouchForTimeBeforeTheFile() {
        try (FakeGateway gw = new FakeGateway()) {
            String name = "first-" + UUID.randomUUID();
            ControlApiProperties.Source src = gw.source(name, tmp);
            List<String> one = List.of(name);
            gw.createdAt = T0.toString();
            gw.add("first-t", 1, 2, T0.plusMinutes(1));
            puller(gw, name, 100, T0.plusHours(1)).pull(src);
            assertThat(marks.gapStart(one, T0.minusHours(1), T0.minusMinutes(30))).isPresent();
            assertThat(marks.gapStart(one, T0, T0.plusMinutes(30))).isEmpty();

            try (FakeGateway old = new FakeGateway()) {
                String n2 = "first-old-" + UUID.randomUUID();
                old.createdAt = null;
                old.add("first-t", 1, 2, T0.plusMinutes(1));
                puller(old, n2, 100, T0.plusHours(1)).pull(old.source(n2, tmp));
                assertThat(marks.gapStart(List.of(n2), T0, T0.plusMinutes(30))).isPresent();
            }
        }
    }

    /**
     * Rows retention deleted before they were read leave a jump in the numbering after the cursor, and the rows they
     * held ended after the mark, so the span from the mark is a gap.
     *
     * <p>Mutation that turns this red: read past a jump in seq as if it were the next row.
     */
    @Test
    void rowsPrunedBeforeTheyWereReadLeaveAGap() {
        try (FakeGateway gw = new FakeGateway()) {
            String name = "prune-" + UUID.randomUUID();
            ControlApiProperties.Source src = gw.source(name, tmp);
            List<String> one = List.of(name);
            OffsetDateTime t1 = T0.plusHours(1);
            for (int i = 0; i < 5; i++) {
                gw.add("prune-t", 1, 2, T0.plusMinutes(i));
            }
            puller(gw, name, 100, t1).pull(src);
            for (int i = 0; i < 5; i++) {
                gw.add("prune-t", 1, 2, t1.plusMinutes(i + 1));
            }
            gw.prune(6, 8);
            puller(gw, name, 100, t1.plusHours(1)).pull(src);
            assertThat(marks.gapStart(one, t1, t1.plusMinutes(10))).contains(t1);
            assertThat(marks.gapStart(one, T0, t1.minusMinutes(1))).isEmpty();
        }
    }

    /**
     * Retention deletes by end time, and rows are numbered in the order they were written, which is not always the order
     * they ended in, so it can delete a row between two it keeps.
     * Such a hole is inside a page, past its first row, and is as lost as one before it.
     *
     * <p>Mutation that turns this red: look for a jump in seq only between the cursor and the page's first row.
     */
    @Test
    void aRowPrunedBetweenTwoKeptRowsLeavesAGap() {
        try (FakeGateway gw = new FakeGateway()) {
            String name = "hole-" + UUID.randomUUID();
            ControlApiProperties.Source src = gw.source(name, tmp);
            List<String> one = List.of(name);
            OffsetDateTime t1 = T0.plusHours(1);
            for (int i = 0; i < 5; i++) {
                gw.add("hole-t", 1, 2, T0.plusMinutes(i));
            }
            puller(gw, name, 100, t1).pull(src);
            for (int i = 0; i < 5; i++) {
                gw.add("hole-t", 1, 2, t1.plusMinutes(i + 1));
            }
            gw.prune(8, 8);
            puller(gw, name, 100, t1.plusHours(1)).pull(src);
            assertThat(ledger.cursor(name).orElseThrow().lastSeq()).isEqualTo(10);
            assertThat(marks.gapStart(one, t1, t1.plusMinutes(10))).contains(t1);
        }
    }

    /**
     * A pull holding a cursor another reader has since moved past rows that retention then deleted sees a jump in seq,
     * and those rows are not lost: the other reader copied them.
     * Its page is refused by the cursor check, and the gap it inferred from the stale cursor must go with it, or every
     * window over those rows stays incomplete for good.
     *
     * <p>Mutation that turns this red: record the inferred gap before, and apart from, the cursor-checked append.
     */
    @Test
    void aStaleCursorLeavesNoGapForRowsAnotherReaderCopied() {
        try (FakeGateway gw = new FakeGateway()) {
            String name = "stale-" + UUID.randomUUID();
            ControlApiProperties.Source src = gw.source(name, tmp);
            List<String> one = List.of(name);
            OffsetDateTime t1 = T0.plusHours(1);
            for (int i = 0; i < 5; i++) {
                gw.add("stale-t", 1, 2, T0.plusMinutes(i));
            }
            puller(gw, name, 100, t1).pull(src);
            for (int i = 0; i < 5; i++) {
                gw.add("stale-t", 1, 2, t1.plusMinutes(i + 1));
            }
            UsageLedger.Cursor read = ledger.cursor(name).orElseThrow();
            // The other replica copies rows 6 to 8 while this pull waits for its page, and retention then deletes them.
            gw.beforePage = () -> {
                assertThat(ledger.appendPage(name, read, new GatewayLedger.Page(gw.ledgerId(), 10, gw.rows(6, 8), null,
                        List.of(), "2000-01-01T00:00:00Z"), false)).isPresent();
                gw.prune(6, 8);
            };
            puller(gw, name, 100, t1.plusHours(1)).pull(src);
            assertThat(ledger.cursor(name).orElseThrow().lastSeq()).isEqualTo(10);
            assertThat(marks.gapStart(one, t1, t1.plusMinutes(10))).isEmpty();
        }
    }

    /**
     * The process behind a replacement ledger may have a clock behind the old one's, and then its records end below the
     * old mark; a mark kept from the old file would vouch for them before they were read.
     *
     * <p>Mutation that turns this red: keep the source's mark when its ledger was replaced.
     */
    @Test
    void aReplacementLedgerWithAnEarlierClockIsNotVouchedForByTheOldMark() {
        try (FakeGateway gw = new FakeGateway()) {
            String name = "behind-" + UUID.randomUUID();
            ControlApiProperties.Source src = gw.source(name, tmp);
            List<String> one = List.of(name);
            gw.add("behind-t", 1, 2, T0);
            puller(gw, name, 100, T0.plusHours(2)).pull(src);
            assertThat(marks.ingestedThrough(one)).contains(T0.plusHours(2));

            gw.replaceLedger(List.of());
            gw.add("behind-t", 1, 2, T0.plusMinutes(10));
            puller(gw, name, 100, T0.plusMinutes(30)).pull(src);
            assertThat(marks.ingestedThrough(one)).contains(T0.plusMinutes(30));
        }
    }

    /**
     * Before a source's first page there is no cursor row to lock, so two replicas can both have read it as unknown.
     * Only one may write, or the second page's cursor stands beside the first page's mark.
     *
     * <p>Mutation that turns this red: append without claiming the source's row first.
     */
    @Test
    void onlyOneOfTwoFirstPagesOfASourceIsAccepted() throws Exception {
        String name = "first-" + UUID.randomUUID();
        GatewayLedger.Page one = new GatewayLedger.Page("one", 0, List.of(), null, List.of(), "2000-01-01T00:00:00Z");
        GatewayLedger.Page two = new GatewayLedger.Page("two", 0, List.of(), null, List.of(), "2000-01-01T00:00:00Z");
        try (var other = java.util.concurrent.Executors.newSingleThreadExecutor()) {
            var second = new TransactionTemplate(transactions).execute(status -> {
                assertThat(appender.append(name, null, one, false, List.of(), null)).isPresent();
                var f = other.submit(() -> appender.append(name, null, two, false, List.of(), null));
                // The second waits on this transaction's row, so it cannot have answered while this one is open.
                assertThatThrownBy(() -> f.get(1, java.util.concurrent.TimeUnit.SECONDS))
                        .isInstanceOf(java.util.concurrent.TimeoutException.class);
                return f;
            });
            assertThat(second.get(10, java.util.concurrent.TimeUnit.SECONDS)).isEmpty();
        }
        assertThat(ledger.cursor(name).orElseThrow().ledgerId()).isEqualTo("one");
    }

    /**
     * A source can go back to a file it had left, as when a volume is brought back, and each switch loses rows of its own.
     *
     * <p>Mutation that turns this red: name a replacement's gap by the two files alone.
     */
    @Test
    void aSwitchBetweenTheSameTwoLedgersLeavesAGapEachTime() {
        try (FakeGateway gw = new FakeGateway()) {
            String name = "back-" + UUID.randomUUID();
            ControlApiProperties.Source src = gw.source(name, tmp);
            for (String id : List.of("a", "b", "a", "b")) {
                gw.switchLedger(id + name);
                puller(gw, name, 100, T0).pull(src);
            }
            assertThat(jdbc.sql("SELECT count(*) FROM ingest_gaps WHERE source = ? AND gap_key LIKE 'replaced:%'")
                    .param(name).query(Long.class).single()).isEqualTo(3);
        }
    }

    /**
     * The mark and the end of an open gap belong to the ledger the page was read from.
     * A replica that paused after its page was committed, while another met the source's replacement ledger, must not
     * move that ledger's mark or close its gap with the old file's watermark, or a window over rows not yet read from
     * the new file is reported complete.
     *
     * <p>Mutation that turns this red: move the mark after the append has committed, outside its transaction.
     */
    @Test
    void aReplacedLedgersGapIsNotClosedByTheOldLedgersWatermark() {
        try (FakeGateway gw = new FakeGateway()) {
            String name = "overtaken-" + UUID.randomUUID();
            ControlApiProperties.Source src = gw.source(name, tmp);
            gw.add("overtaken-t", 1, 2, T0);
            puller(gw, name, 100, T0.plusHours(1)).pull(src);
            gw.add("overtaken-t", 1, 2, T0.plusHours(1));
            UsagePageAppender pausing = new UsagePageAppender(ledger, marks, registry) {
                @Override
                public java.util.Optional<UsageLedger.Appended> append(String source, UsageLedger.Cursor expected,
                        GatewayLedger.Page page, boolean reset, List<Gap> gaps, End end) {
                    java.util.Optional<UsageLedger.Appended> a = appender.append(source, expected, page, reset, gaps, end);
                    UsageLedger.Cursor now = ledger.cursor(source).orElseThrow();
                    appender.append(source, now, new GatewayLedger.Page("replacement", 5, List.of(), null, List.of(),
                                    "2000-01-01T00:00:00Z"), true,
                            List.of(new Gap("replaced:" + now.ledgerId() + "->replacement", T0, null, null, "replaced")), null);
                    return a;
                }
            };
            puller(gw, name, 100, T0.plusHours(2), marks, pausing).pull(src);
            assertThat(ledger.cursor(name).orElseThrow().ledgerId()).isEqualTo("replacement");
            OffsetDateTime later = OffsetDateTime.now().plusDays(1);
            assertThat(marks.gapStart(List.of(name), later, later.plusHours(1))).contains(T0);
        }
    }

    private UsagePuller puller(FakeGateway gw, String name, int pageSize) {
        return puller(gw, name, pageSize, T0);
    }

    private UsagePuller puller(FakeGateway gw, String name, int pageSize, OffsetDateTime now) {
        return puller(gw, name, pageSize, now, marks);
    }

    /** A puller over gw, whose watermark is set to now: the gateway's clock with nothing queued. */
    private UsagePuller puller(FakeGateway gw, String name, int pageSize, OffsetDateTime now, IngestMarks marks) {
        // The appender writes the marks, so one over the caller's marks is needed for a test that watches them.
        return puller(gw, name, pageSize, now, marks,
                marks == this.marks ? appender : new UsagePageAppender(ledger, marks, registry));
    }

    private UsagePuller puller(FakeGateway gw, String name, int pageSize, OffsetDateTime now, IngestMarks marks,
            UsagePageAppender appender) {
        gw.now = now;
        ControlApiProperties props = new ControlApiProperties(List.of(),
                new ControlApiProperties.KeySnapshot(false, "ns", "s", Duration.ofHours(1)),
                new ControlApiProperties.Usage(List.of(), List.of(), Duration.ofHours(1), pageSize));
        // No replicas are configured here, so looking for them has no name to ask for.
        UsageSources sources = new UsageSources(props, registry, url -> Set.of());
        return new UsagePuller(props, sources, client, ledger, marks, appender);
    }

    /**
     * A window is half-open: a record that ended exactly at its end belongs to the next window and to that one only.
     * With a closed end two adjacent windows would both count it, and a tenant's hours would sum to more than its day.
     */
    @Test
    void aRecordEndingExactlyAtAWindowsEndCountsInTheNextWindowOnly() {
        String tenant = "edge-" + UUID.randomUUID();
        OffsetDateTime edge = T0.plusDays(40);
        ledger.append("edge-src", UUID.randomUUID().toString(), List.of(row(1, tenant, 3, 5, edge)));

        assertThat(ledger.totals(tenant, edge.minusHours(1), edge).requests()).isEqualTo(0);
        assertThat(ledger.totals(tenant, edge, edge.plusHours(1)).requests()).isEqualTo(1);
    }

    static GatewayLedger.Row row(long seq, String tenant, long in, long out, OffsetDateTime ended) {
        return new GatewayLedger.Row(seq, UUID.randomUUID().toString(), "rid-" + seq, tenant, "m", 200, "completed", "",
                "engine_final", in, out, 0, null, "", ended.minusSeconds(1).toString(), ended.toString());
    }
}
