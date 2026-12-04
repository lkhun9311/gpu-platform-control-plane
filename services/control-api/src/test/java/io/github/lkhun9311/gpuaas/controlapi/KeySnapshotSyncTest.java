package io.github.lkhun9311.gpuaas.controlapi;

import static org.assertj.core.api.Assertions.assertThat;

import io.github.lkhun9311.gpuaas.controlapi.config.Role;
import io.github.lkhun9311.gpuaas.controlapi.key.ApiKeyService;
import io.github.lkhun9311.gpuaas.controlapi.key.KeyMaterial;
import io.github.lkhun9311.gpuaas.controlapi.key.KeySnapshotPublisher;
import io.github.lkhun9311.gpuaas.controlapi.key.KeySnapshotSync;
import io.github.lkhun9311.gpuaas.controlapi.security.Caller;
import io.github.lkhun9311.gpuaas.controlapi.tenant.TenantService;
import java.sql.SQLException;
import java.util.List;
import java.util.Map;
import java.util.concurrent.atomic.AtomicReference;
import javax.sql.DataSource;
import org.junit.jupiter.api.Test;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.test.context.TestConfiguration;
import org.springframework.context.annotation.Bean;
import org.springframework.context.annotation.Primary;
import org.springframework.jdbc.datasource.DataSourceTransactionManager;
import org.springframework.jdbc.core.simple.JdbcClient;
import org.springframework.jdbc.datasource.AbstractDataSource;
import org.springframework.transaction.support.TransactionTemplate;

/** What the gateway is handed: active inference keys by hash, and nothing at all when the database cannot be read. */
class KeySnapshotSyncTest extends PostgresTest {

    /** Records what was published instead of writing a Secret. */
    static final AtomicReference<Map<String, String>> PUBLISHED = new AtomicReference<>();

    @TestConfiguration
    static class Capture {
        @Bean
        @Primary
        KeySnapshotPublisher capture() {
            return (version, entries) -> {
                PUBLISHED.set(Map.copyOf(entries));
                return version;
            };
        }
    }

    static final Caller ROOT = new Caller("root", null, Role.ADMIN, null);

    @Autowired ApiKeyService keys;
    @Autowired TenantService tenants;
    @Autowired KeySnapshotSync sync;
    @Autowired TransactionTemplate tx;
    @Autowired JdbcClient jdbc;

    @Test
    void publishesActiveKeysByHashAndDropsRevokedOnes() {
        if (tenants.find("snap-t").isEmpty()) {
            tx.executeWithoutResult(s -> tenants.create(ROOT, "snap-t", "snap"));
        }
        ApiKeyService.IssuedKey a = keys.issue(ROOT, "snap-t", List.of("inference"));
        ApiKeyService.IssuedKey b = keys.issue(ROOT, "snap-t", null);
        assertThat(sync.publish()).isTrue();
        assertThat(PUBLISHED.get())
                .containsEntry(KeyMaterial.hash(a.secret()), "snap-t")
                .containsEntry(KeyMaterial.hash(b.secret()), "snap-t")
                .doesNotContainKey(a.secret());
        keys.revoke(ROOT, "snap-t", a.key().id());
        assertThat(sync.publish()).isTrue();
        assertThat(PUBLISHED.get()).doesNotContainKey(KeyMaterial.hash(a.secret()))
                .containsKey(KeyMaterial.hash(b.secret()));
        KeySnapshotSync.Status st = sync.status();
        assertThat(st.publishedVersion()).isEqualTo(st.databaseVersion());
    }

    /** With publishing off nothing reaches the gateway, so no version may be recorded as published. */
    @Test
    void aDisabledPublisherRecordsNothingAsPublished() {
        KeySnapshotSync off = new KeySnapshotSync(jdbc, KeySnapshotPublisher.DISABLED, tx);
        long before = off.status().publishedVersion();
        assertThat(off.publish()).isFalse();
        assertThat(off.status().publishedVersion()).isEqualTo(before);
        assertThat(off.status().lastError()).isEqualTo("publishing is off");
    }

    /**
     * A database that cannot be read publishes nothing, so the gateway keeps its last snapshot instead of an empty one.
     * Mutation that turns this red: publish an empty set when the read fails.
     */
    @Test
    void anUnreadableDatabasePublishesNothing() {
        DataSource down = new AbstractDataSource() {
            @Override
            public java.sql.Connection getConnection() throws SQLException {
                throw new SQLException("connection refused");
            }

            @Override
            public java.sql.Connection getConnection(String u, String p) throws SQLException {
                throw new SQLException("connection refused");
            }
        };
        AtomicReference<Map<String, String>> sent = new AtomicReference<>();
        KeySnapshotPublisher spy = (version, entries) -> {
            sent.set(entries);
            return version;
        };
        KeySnapshotSync broken = new KeySnapshotSync(JdbcClient.create(down), spy,
                new TransactionTemplate(new DataSourceTransactionManager(down)));
        assertThat(broken.publish()).isFalse();
        assertThat(sent.get()).as("a snapshot was published from a database that could not be read").isNull();
    }
}
