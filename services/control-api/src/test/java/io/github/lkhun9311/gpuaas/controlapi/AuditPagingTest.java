package io.github.lkhun9311.gpuaas.controlapi;

import static org.assertj.core.api.Assertions.assertThat;

import io.github.lkhun9311.gpuaas.controlapi.audit.AuditLog;
import io.github.lkhun9311.gpuaas.controlapi.config.Role;
import io.github.lkhun9311.gpuaas.controlapi.security.Caller;
import java.io.IOException;
import java.nio.file.Files;
import java.nio.file.Path;
import java.util.ArrayList;
import java.util.List;
import java.util.Map;
import java.util.UUID;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.TimeUnit;
import java.util.stream.Stream;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.api.Timeout;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.jdbc.core.simple.JdbcClient;
import org.springframework.transaction.support.TransactionTemplate;

/**
 * A reader that pages the audit log by the last id it saw reads every entry, also one whose transaction took its id
 * first and committed last.
 *
 * <p>Mutation that turns the first test red: drop the advisory lock from {@code AuditLog.record}, or take it in a
 * statement after the insert.
 * Mutation that turns the second red: drop the lock from the insert in {@code JdbcReleaseJournal}.
 */
class AuditPagingTest extends PostgresTest {

    static final Caller ROOT = new Caller("root", null, Role.ADMIN, null);

    @Autowired AuditLog audit;
    @Autowired JdbcClient jdbc;
    @Autowired TransactionTemplate tx;

    @Test
    @Timeout(60)
    void aReaderPagingByIdSeesAnEntryThatCommittedLate() throws Exception {
        String tenant = "audit-" + UUID.randomUUID();
        CountDownLatch slowHasItsId = new CountDownLatch(1);
        CountDownLatch readerHasRead = new CountDownLatch(1);
        Thread slow = new Thread(() -> tx.executeWithoutResult(s -> {
            audit.record(ROOT, "key.revoke", tenant, "api_key", "slow", Map.of());
            slowHasItsId.countDown();
            await(readerHasRead);
        }));
        slow.start();
        assertThat(slowHasItsId.await(20, TimeUnit.SECONDS)).isTrue();
        // A second writer that starts while the first is still open: without an order it commits first, with the
        // higher id.
        Thread fast = new Thread(() -> tx.executeWithoutResult(
                s -> audit.record(ROOT, "key.issue", tenant, "api_key", "fast", Map.of())));
        long before = lastId();
        fast.start();
        // The reader must page while the second writer is really waiting, not before it reached its insert.
        assertThat(waitsForTheAppendLock()).as("the second writer waits for the first to end").isTrue();
        // The waiting writer has not taken an id yet: one taken before the lock could still commit out of order.
        assertThat(lastId()).isEqualTo(before);

        List<String> seen = new ArrayList<>();
        long cursor = page(tenant, 0, seen);
        readerHasRead.countDown();
        slow.join();
        fast.join();
        page(tenant, cursor, seen);

        assertThat(seen).containsExactly("slow", "fast");
    }

    /** Whether a session comes to wait for an advisory lock within 10s, as Postgres itself reports it. */
    private boolean waitsForTheAppendLock() throws InterruptedException {
        for (int i = 0; i < 500; i++) {
            long waiting = jdbc.sql("SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted")
                    .query(Long.class).single();
            if (waiting > 0) {
                return true;
            }
            Thread.sleep(20);
        }
        return false;
    }

    private long lastId() {
        return jdbc.sql("SELECT last_value FROM audit_log_id_seq").query(Long.class).single();
    }

    /**
     * Every statement in the main sources that inserts into audit_log takes the append lock in the same statement.
     * One writer without it is enough to bring the gap back, and nothing else would show it.
     */
    @Test
    void everyInsertIntoTheAuditLogTakesTheAppendLock() throws IOException {
        String lock = "WITH ordered AS MATERIALIZED (SELECT pg_advisory_xact_lock(";
        int inserts = 0;
        try (Stream<Path> files = Files.walk(Path.of("src/main"))) {
            for (Path f : files.filter(p -> p.toString().endsWith(".java") || p.toString().endsWith(".kt")).toList()) {
                String[] parts = Files.readString(f).split("INSERT INTO audit_log", -1);
                for (int i = 0; i + 1 < parts.length; i++) {
                    inserts++;
                    // The lock is the line before the insert, so it ends the text that precedes it.
                    assertThat(parts[i].stripTrailing()).as("insert %d of %s", i + 1, f).contains(lock);
                    assertThat(parts[i].substring(parts[i].lastIndexOf(lock)).lines().count())
                            .as("the lock opens the statement of insert %d of %s", i + 1, f).isLessThanOrEqualTo(2);
                }
            }
        }
        assertThat(inserts).as("the scan found the inserts it is about").isGreaterThanOrEqualTo(2);
    }

    private long page(String tenant, long cursor, List<String> seen) {
        for (AuditLog.Entry e : audit.list(tenant, cursor, 100)) {
            seen.add(e.targetId());
            cursor = e.id();
        }
        return cursor;
    }

    private static void await(CountDownLatch latch) {
        try {
            latch.await(20, TimeUnit.SECONDS);
        } catch (InterruptedException e) {
            Thread.currentThread().interrupt();
        }
    }
}
