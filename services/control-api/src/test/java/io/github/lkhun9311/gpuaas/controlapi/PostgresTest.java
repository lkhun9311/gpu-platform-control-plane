package io.github.lkhun9311.gpuaas.controlapi;

import org.springframework.boot.test.context.SpringBootTest;
import org.springframework.boot.testcontainers.service.connection.ServiceConnection;
import org.springframework.test.context.ActiveProfiles;
import org.testcontainers.containers.PostgreSQLContainer;

/**
 * One real Postgres for every test class, started once.
 *
 * <p>It is a real Postgres rather than H2 because the ledger's guarantees live in Postgres itself: ON CONFLICT, the
 * append-only triggers, FOR UPDATE on the cursor and REPEATABLE READ for the key snapshot.
 */
@SpringBootTest
@ActiveProfiles("test")
public abstract class PostgresTest {

    @ServiceConnection
    static final PostgreSQLContainer<?> POSTGRES = new PostgreSQLContainer<>("postgres:16-alpine")
            .withCreateContainerCmdModifier(cmd -> {
                // On a shared host the database may be confined to some CPUs; unset, it may use them all.
                String cpus = System.getenv("TESTCONTAINERS_CPUSET");
                if (cpus != null && !cpus.isBlank()) {
                    cmd.getHostConfig().withCpusetCpus(cpus);
                }
            });

    static {
        POSTGRES.start();
    }
}
