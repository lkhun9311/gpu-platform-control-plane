package io.github.lkhun9311.gpuaas.controlapi;

import static org.assertj.core.api.Assertions.assertThat;

import io.fabric8.kubernetes.api.model.Secret;
import io.fabric8.kubernetes.api.model.SecretBuilder;
import io.fabric8.kubernetes.client.KubernetesClient;
import io.fabric8.kubernetes.client.server.mock.EnableKubernetesMockClient;
import io.github.lkhun9311.gpuaas.controlapi.key.KeyMaterial;
import io.github.lkhun9311.gpuaas.controlapi.key.KubernetesSecretPublisher;
import java.nio.charset.StandardCharsets;
import java.util.Base64;
import java.util.Map;
import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;

/** The Secret write against an apiserver that keeps state, so resourceVersion conflicts are real. */
@EnableKubernetesMockClient(crud = true)
class KubernetesSecretPublisherTest {

    static final String NS = "gw";
    static final String NAME = "gateway-api-keys";

    KubernetesClient client;
    KubernetesSecretPublisher publisher;

    @BeforeEach
    void secret() {
        client.secrets().inNamespace(NS).resource(new SecretBuilder()
                        .withNewMetadata().withName(NAME).withNamespace(NS).endMetadata()
                        .addToData("hand-made-key", b64("legacy-tenant"))
                        .build())
                .create();
        publisher = new KubernetesSecretPublisher(client, NS, NAME);
    }

    /** The vector internal/gateway/tenant_test.go pins too, so both sides name an entry the same way. */
    @Test
    void entryNameMatchesTheGateway() {
        assertThat(KeyMaterial.ENTRY_PREFIX + KeyMaterial.hash("issued-key"))
                .isEqualTo("sha256-70b93791334a4d9aa4e2e802434d2cbda5e29ac493325875c93c596a971c690f");
    }

    @Test
    void writesHashedEntriesAndKeepsHandMadeOnes() {
        assertThat(publisher.publish(1, Map.of("aa", "team-a", "bb", "team-b"))).isEqualTo(1);
        Secret s = read();
        assertThat(s.getData()).containsOnlyKeys("hand-made-key", "sha256-aa", "sha256-bb");
        assertThat(s.getData().get("sha256-aa")).isEqualTo(b64("team-a"));
        assertThat(s.getData().get("hand-made-key")).isEqualTo(b64("legacy-tenant"));
    }

    /** A revoked key is removed by its absence from the next set. */
    @Test
    void aKeyLeftOutIsRemoved() {
        publisher.publish(1, Map.of("aa", "team-a", "bb", "team-b"));
        publisher.publish(2, Map.of("bb", "team-b"));
        assertThat(read().getData()).containsOnlyKeys("hand-made-key", "sha256-bb");
    }

    /**
     * An older set never overwrites a newer one, or a slow writer could bring a revoked key back.
     * Mutation that turns this red: drop the version comparison in publishOnce.
     */
    @Test
    void anOlderSetDoesNotOverwriteANewerOne() {
        publisher.publish(5, Map.of("bb", "team-b"));
        assertThat(publisher.publish(4, Map.of("aa", "team-a", "bb", "team-b"))).isEqualTo(5);
        assertThat(read().getData()).containsOnlyKeys("hand-made-key", "sha256-bb");
    }

    /** An unchanged set writes nothing, so the resync timer does not churn the gateway's watch. */
    @Test
    void anUnchangedSetIsNotRewritten() {
        publisher.publish(3, Map.of("aa", "team-a"));
        String rv = read().getMetadata().getResourceVersion();
        publisher.publish(3, Map.of("aa", "team-a"));
        assertThat(read().getMetadata().getResourceVersion()).isEqualTo(rv);
    }

    /** A hashed entry edited by hand is put back by the next pass at the same version. */
    @Test
    void aHandEditedEntryIsRepaired() {
        publisher.publish(3, Map.of("aa", "team-a"));
        Secret s = read();
        s.getData().put("sha256-zz", b64("intruder"));
        client.secrets().inNamespace(NS).resource(s).update();
        publisher.publish(3, Map.of("aa", "team-a"));
        assertThat(read().getData()).containsOnlyKeys("hand-made-key", "sha256-aa");
    }

    @Test
    void aMissingSecretIsCreated() {
        client.secrets().inNamespace(NS).withName(NAME).delete();
        publisher.publish(1, Map.of("aa", "team-a"));
        assertThat(read().getData()).containsOnlyKeys("sha256-aa");
    }

    private Secret read() {
        return client.secrets().inNamespace(NS).withName(NAME).get();
    }

    private static String b64(String s) {
        return Base64.getEncoder().encodeToString(s.getBytes(StandardCharsets.UTF_8));
    }
}
