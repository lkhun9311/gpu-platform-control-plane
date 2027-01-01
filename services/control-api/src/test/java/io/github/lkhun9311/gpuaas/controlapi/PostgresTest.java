package io.github.lkhun9311.gpuaas.controlapi;

import io.github.lkhun9311.gpuaas.controlapi.grpc.TestPki;
import io.github.lkhun9311.gpuaas.controlapi.security.TestIssuer;
import org.springframework.boot.test.context.SpringBootTest;
import org.springframework.boot.testcontainers.service.connection.ServiceConnection;
import org.springframework.test.context.ActiveProfiles;
import org.springframework.test.context.DynamicPropertyRegistry;
import org.springframework.test.context.DynamicPropertySource;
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
            // Spring keeps every context the suite has started, each with a pool of its own, and together they pass the default of 100.
            .withCommand("postgres", "-c", "fsync=off", "-c", "max_connections=300")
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

    /** The certificate is made at run time, so its path cannot be in application-test.yaml. */
    @DynamicPropertySource
    static void servingCertificate(DynamicPropertyRegistry registry) {
        registry.add("control-api.grpc.tls.certificate-file", TestPki::getCertificateFile);
        registry.add("control-api.grpc.tls.private-key-file", TestPki::getPrivateKeyFile);
    }

    /** The issuer's key is made at run time too, and its callers are listed where the key set is written. */
    @DynamicPropertySource
    static void tokenIssuer(DynamicPropertyRegistry registry) {
        TestIssuer.register(registry);
    }
}
