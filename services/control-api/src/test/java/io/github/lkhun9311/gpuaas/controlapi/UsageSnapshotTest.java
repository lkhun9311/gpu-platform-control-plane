package io.github.lkhun9311.gpuaas.controlapi;

import static org.assertj.core.api.Assertions.assertThat;

import io.github.lkhun9311.gpuaas.controlapi.config.Role;
import io.github.lkhun9311.gpuaas.controlapi.security.Caller;
import io.github.lkhun9311.gpuaas.controlapi.tenant.TenantService;
import io.github.lkhun9311.gpuaas.controlapi.usage.UsageLedger;
import io.github.lkhun9311.gpuaas.controlapi.usage.persistence.JdbcCachedInput;
import io.github.lkhun9311.gpuaas.controlapi.usage.port.CachedInputQuery;
import io.github.lkhun9311.gpuaas.controlapi.usage.port.TenantUsageQuery;
import java.time.OffsetDateTime;
import java.util.List;
import java.util.UUID;
import java.util.concurrent.CompletableFuture;
import java.util.concurrent.atomic.AtomicReference;
import org.junit.jupiter.api.Test;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.test.context.TestConfiguration;
import org.springframework.context.annotation.Bean;
import org.springframework.context.annotation.Primary;
import org.springframework.transaction.support.TransactionTemplate;

/** A tenant's totals and its cached input are of one moment, also while a pull adds rows between the two reads. */
class UsageSnapshotTest extends PostgresTest {

    /** What commits between the two reads, once. */
    static final AtomicReference<Runnable> BETWEEN = new AtomicReference<>();

    @TestConfiguration
    static class Interrupted {
        @Bean
        @Primary
        CachedInputQuery interrupted(JdbcCachedInput real) {
            return (tenant, window) -> {
                Runnable between = BETWEEN.getAndSet(null);
                if (between != null) {
                    // Another thread has a connection of its own, so its rows commit outside the reader's transaction.
                    CompletableFuture.runAsync(between).join();
                }
                return real.cachedInput(tenant, window);
            };
        }
    }

    static final Caller ROOT = new Caller("root", null, Role.ADMIN, null);
    static final OffsetDateTime T0 = UsageLedgerTest.T0;

    @Autowired TenantUsageQuery usage;
    @Autowired UsageLedger ledger;
    @Autowired TenantService tenants;
    @Autowired TransactionTemplate tx;

    @Test
    void aPullBetweenTheTwoReadsIsInNeitherOfThem() {
        String tenant = "snapshot-" + UUID.randomUUID().toString().substring(0, 8);
        tx.executeWithoutResult(s -> tenants.create(ROOT, tenant, "snapshot"));
        ledger.append(tenant, "L", List.of(UsageLedgerTest.cached(UsageLedgerTest.row(1, tenant, 100, 1, T0), 60L)));
        BETWEEN.set(() -> ledger.append(tenant, "L",
                List.of(UsageLedgerTest.cached(UsageLedgerTest.row(2, tenant, 900, 1, T0), 900L))));

        TenantUsageQuery.TenantUsage first = usage.usage(tenant, T0.minusHours(1), T0.plusHours(1));
        assertThat(BETWEEN.get()).as("the pull ran").isNull();
        assertThat(first.totals().requests()).isEqualTo(1);
        assertThat(first.cachedInput()).isEqualTo(new CachedInputQuery.CachedInput(1, 0, 100L, 60L));

        TenantUsageQuery.TenantUsage next = usage.usage(tenant, T0.minusHours(1), T0.plusHours(1));
        assertThat(next.totals().requests()).isEqualTo(2);
        assertThat(next.cachedInput()).isEqualTo(new CachedInputQuery.CachedInput(2, 0, 1000L, 960L));
    }
}
