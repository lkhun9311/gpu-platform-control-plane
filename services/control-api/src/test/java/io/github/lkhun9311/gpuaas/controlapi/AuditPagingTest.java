package io.github.lkhun9311.gpuaas.controlapi;

import static org.assertj.core.api.Assertions.assertThat;

import io.github.lkhun9311.gpuaas.controlapi.audit.AuditLog;
import io.github.lkhun9311.gpuaas.controlapi.config.Role;
import io.github.lkhun9311.gpuaas.controlapi.security.Caller;
import java.util.ArrayList;
import java.util.List;
import java.util.Map;
import java.util.UUID;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.TimeUnit;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.api.Timeout;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.jdbc.core.simple.JdbcClient;
import org.springframework.transaction.support.TransactionTemplate;

/**
 * A reader that pages the audit log by the last id it saw reads every entry, also one whose transaction took its id
 * first and committed last.
 *
 * <p>Mutation that turns this red: drop the advisory lock from {@code AuditLog.record}, or take it in a statement
 * after the insert.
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
        fast.join(1000);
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

    private long lastId() {
        return jdbc.sql("SELECT last_value FROM audit_log_id_seq").query(Long.class).single();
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
