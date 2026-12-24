package io.github.lkhun9311.gpuaas.controlapi;

import static org.assertj.core.api.Assertions.assertThat;

import java.sql.Connection;
import java.sql.ResultSet;
import java.sql.Statement;
import javax.sql.DataSource;
import org.flywaydb.core.Flyway;
import org.junit.jupiter.api.Test;
import org.springframework.beans.factory.annotation.Autowired;

/** What an upgrade does to a source an earlier build had read with its own clock as the mark. */
class MarkResetMigrationTest extends PostgresTest {

    private static final String SCHEMA = "mark_reset";

    @Autowired DataSource dataSource;

    /** Mutation that turns this red: drop either statement of V6. */
    @Test
    void anUpgradeDropsTheOldMarkAndVouchesForNothingBeforeTheNextOne() throws Exception {
        flyway("5").migrate();
        try (Connection c = dataSource.getConnection(); Statement s = c.createStatement()) {
            s.execute("INSERT INTO " + SCHEMA + ".ingest_cursors (source, ledger_id, last_seq, resets, updated_at, caught_up_at)"
                    + " VALUES ('old', 'file', 7, 0, now(), now())");
        }
        flyway("6").migrate();
        try (Connection c = dataSource.getConnection(); Statement s = c.createStatement()) {
            try (ResultSet r = s.executeQuery("SELECT last_seq, caught_up_at FROM " + SCHEMA + ".ingest_cursors")) {
                assertThat(r.next()).isTrue();
                assertThat(r.getLong(1)).isEqualTo(7);
                assertThat(r.getObject(2)).isNull();
            }
            try (ResultSet r = s.executeQuery("SELECT from_at = 'epoch', to_at FROM " + SCHEMA + ".ingest_gaps")) {
                assertThat(r.next()).isTrue();
                assertThat(r.getBoolean(1)).isTrue();
                assertThat(r.getObject(2)).isNull();
                assertThat(r.next()).isFalse();
            }
        }
    }

    private Flyway flyway(String target) {
        return Flyway.configure().dataSource(dataSource).schemas(SCHEMA).locations("classpath:db/migration").target(target).load();
    }
}
