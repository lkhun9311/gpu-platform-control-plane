package io.github.lkhun9311.gpuaas.controlapi.key;

import java.time.OffsetDateTime;
import java.util.HashMap;
import java.util.Map;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;
import org.springframework.jdbc.core.simple.JdbcClient;
import org.springframework.scheduling.annotation.Scheduled;
import org.springframework.stereotype.Component;
import org.springframework.transaction.annotation.Isolation;
import org.springframework.transaction.support.TransactionTemplate;

/**
 * Copies the active keys from the database into the gateway's Secret.
 *
 * <p>It runs right after every key change and again on a timer.
 * The timer is what makes a failed write harmless: the database is the truth, and the next pass writes it again.
 * A pass that cannot read the database writes nothing, so a database outage leaves the last snapshot in place instead
 * of an empty one that would refuse every key.
 */
@Component
public class KeySnapshotSync {

    private static final Logger log = LoggerFactory.getLogger(KeySnapshotSync.class);

    /** What one pass found. */
    public record Status(long databaseVersion, long publishedVersion, OffsetDateTime publishedAt, String lastError) {}

    private record Snapshot(long version, Map<String, String> entries) {}

    private final JdbcClient jdbc;
    private final KeySnapshotPublisher publisher;
    private final TransactionTemplate snapshotTx;
    private volatile String lastError;

    public KeySnapshotSync(JdbcClient jdbc, KeySnapshotPublisher publisher, TransactionTemplate tx) {
        this.jdbc = jdbc;
        this.publisher = publisher;
        this.snapshotTx = new TransactionTemplate(tx.getTransactionManager());
        // The version and the keys must come from one snapshot, or a version could be published beside a key set it
        // does not describe.
        this.snapshotTx.setIsolationLevel(Isolation.REPEATABLE_READ.value());
        this.snapshotTx.setReadOnly(true);
    }

    /**
     * Publishes the current key set; one pass at a time, so two passes in this process cannot interleave their reads
     * and writes.
     *
     * @return true when the Secret holds this pass's version or a newer one
     */
    public synchronized boolean publish() {
        if (!publisher.enabled()) {
            lastError = "publishing is off";
            return false;
        }
        Snapshot s;
        try {
            s = snapshotTx.execute(st -> read());
        } catch (RuntimeException e) {
            lastError = "read keys: " + e.getMessage();
            log.warn("key snapshot not published: the database could not be read; the gateway keeps the last one", e);
            return false;
        }
        try {
            long now = publisher.publish(s.version(), s.entries());
            if (now > s.version()) {
                // The Secret is ahead of this database, which is either a newer writer or a database restored from an
                // older backup; the second must not be papered over, so it is reported until an operator acts.
                lastError = "secret is at version " + now + " and the database at " + s.version();
                log.error("key snapshot not published: {}", lastError);
                return false;
            }
            jdbc.sql("""
                    UPDATE key_snapshot_state SET published_version = GREATEST(published_version, ?), published_at = now()
                    WHERE id = 1""")
                    .param(s.version())
                    .update();
            lastError = null;
            return true;
        } catch (RuntimeException e) {
            lastError = "write secret: " + e.getMessage();
            log.warn("key snapshot not published; the next pass retries", e);
            return false;
        }
    }

    @Scheduled(fixedDelayString = "${control-api.key-snapshot.resync}", initialDelayString = "${control-api.key-snapshot.resync}",
            scheduler = KeySnapshotConfig.RESYNC_SCHEDULER)
    public void resync() {
        publish();
    }

    public Status status() {
        return jdbc.sql("SELECT version, published_version, published_at FROM key_snapshot_state WHERE id = 1")
                .query((rs, i) -> new Status(rs.getLong(1), rs.getLong(2), rs.getObject(3, OffsetDateTime.class), lastError))
                .single();
    }

    private Snapshot read() {
        long version = jdbc.sql("SELECT version FROM key_snapshot_state WHERE id = 1").query(Long.class).single();
        Map<String, String> entries = new HashMap<>();
        jdbc.sql("SELECT key_hash, tenant_id FROM api_keys WHERE status = 'active' AND 'inference' = ANY (scopes)")
                .query(rs -> {
                    entries.put(rs.getString(1), rs.getString(2));
                });
        return new Snapshot(version, entries);
    }
}
