package io.github.lkhun9311.gpuaas.controlapi;

import static org.assertj.core.api.Assertions.assertThat;

import io.github.lkhun9311.gpuaas.controlapi.config.Role;
import io.github.lkhun9311.gpuaas.controlapi.key.ApiKeyService;
import io.github.lkhun9311.gpuaas.controlapi.security.Caller;
import io.github.lkhun9311.gpuaas.controlapi.tenant.TenantService;
import java.util.List;
import org.junit.jupiter.api.Test;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.jdbc.core.simple.JdbcClient;
import org.springframework.transaction.support.TransactionTemplate;

/**
 * A second revoke of the same key is a retry, not a new revocation: the key, the key-set version and the append-only
 * audit log are as the first revoke left them.
 *
 * <p>Mutation that turns this red: drop {@code AND status = 'active'} from the revoke's UPDATE.
 */
class RevokeTwiceTest extends PostgresTest {

    static final Caller ROOT = new Caller("root", null, Role.ADMIN, null);
    static final Caller OTHER = new Caller("second-admin", null, Role.ADMIN, null);

    @Autowired ApiKeyService keys;
    @Autowired TenantService tenants;
    @Autowired TransactionTemplate tx;
    @Autowired JdbcClient jdbc;

    @Test
    void aSecondRevokeChangesNothing() {
        if (tenants.find("revoke-twice").isEmpty()) {
            tx.executeWithoutResult(s -> tenants.create(ROOT, "revoke-twice", "revoke twice"));
        }
        ApiKeyService.IssuedKey issued = keys.issue(ROOT, "revoke-twice", List.of("inference"));
        ApiKeyService.RevokedKey first = keys.revoke(ROOT, "revoke-twice", issued.key().id());
        long audits = revokeAudits(issued);

        ApiKeyService.RevokedKey second = keys.revoke(OTHER, "revoke-twice", issued.key().id());

        assertThat(second.key().revokedAt()).isEqualTo(first.key().revokedAt());
        assertThat(second.key().revokedBy()).isEqualTo("root");
        assertThat(second.key().version()).isEqualTo(first.key().version());
        assertThat(second.snapshotVersion()).isEqualTo(first.snapshotVersion());
        assertThat(revokeAudits(issued)).isEqualTo(audits).isEqualTo(1);
    }

    private long revokeAudits(ApiKeyService.IssuedKey issued) {
        return jdbc.sql("SELECT count(*) FROM audit_log WHERE action = 'key.revoke' AND target_id = ?")
                .param(issued.key().id().toString())
                .query(Long.class)
                .single();
    }
}
