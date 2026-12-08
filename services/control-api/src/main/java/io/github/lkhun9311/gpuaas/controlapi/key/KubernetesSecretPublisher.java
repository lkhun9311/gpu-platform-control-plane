package io.github.lkhun9311.gpuaas.controlapi.key;

import io.fabric8.kubernetes.api.model.Secret;
import io.fabric8.kubernetes.api.model.SecretBuilder;
import io.fabric8.kubernetes.client.KubernetesClient;
import io.fabric8.kubernetes.client.KubernetesClientException;
import io.micrometer.observation.Observation;
import io.micrometer.observation.ObservationRegistry;
import java.nio.charset.StandardCharsets;
import java.util.Base64;
import java.util.HashMap;
import java.util.Map;
import java.util.Objects;

/**
 * Writes the key set into the Secret the gateway already watches.
 *
 * <p>The gateway reads that Secret through its informer cache on every request, so a write here reaches it in one
 * watch event, and the Secret stays in the apiserver whatever happens to this service or its database.
 * That is the last good snapshot the gateway keeps serving from.
 *
 * <p>Only entries under the hashed prefix are this service's.
 * Plaintext entries an operator put there by hand are carried over untouched, so adopting the control API does not
 * cut off a key issued the old way.
 */
public class KubernetesSecretPublisher implements KeySnapshotPublisher {

    /** The key-set version last written, so an older writer can see it lost the race and stop. */
    public static final String VERSION_ANNOTATION = "control-api.gpuaas.io/key-snapshot-version";

    private static final int ATTEMPTS = 5;

    private final KubernetesClient client;
    private final String namespace;
    private final String name;
    private final ObservationRegistry observations;

    public KubernetesSecretPublisher(KubernetesClient client, String namespace, String name) {
        this(client, namespace, name, ObservationRegistry.NOOP);
    }

    public KubernetesSecretPublisher(KubernetesClient client, String namespace, String name,
            ObservationRegistry observations) {
        this.client = client;
        this.namespace = namespace;
        this.name = name;
        this.observations = observations;
    }

    /** Observed as one span, so a key request's trace shows the Secret write and its conflict retries under it. */
    @Override
    public long publish(long version, Map<String, String> entries) {
        return Observation.createNotStarted("control_api.key_snapshot.publish", observations)
                .contextualName("publish key snapshot")
                .observe(() -> publishWithRetries(version, entries));
    }

    private long publishWithRetries(long version, Map<String, String> entries) {
        KubernetesClientException last = null;
        for (int attempt = 0; attempt < ATTEMPTS; attempt++) {
            try {
                return publishOnce(version, entries);
            } catch (KubernetesClientException e) {
                // 409 is another writer between our read and our write; read again and retry on top of it.
                if (e.getCode() != 409) {
                    throw e;
                }
                last = e;
            }
        }
        throw last;
    }

    private long publishOnce(long version, Map<String, String> entries) {
        Secret current = client.secrets().inNamespace(namespace).withName(name).get();
        Map<String, String> data = new HashMap<>();
        if (current != null && current.getData() != null) {
            current.getData().forEach((k, v) -> {
                if (!k.startsWith(KeyMaterial.ENTRY_PREFIX)) {
                    data.put(k, v);
                }
            });
        }
        Base64.Encoder b64 = Base64.getEncoder();
        entries.forEach((hash, tenant) ->
                data.put(KeyMaterial.ENTRY_PREFIX + hash, b64.encodeToString(tenant.getBytes(StandardCharsets.UTF_8))));
        if (current == null) {
            client.secrets().inNamespace(namespace).resource(new SecretBuilder()
                            .withNewMetadata()
                            .withName(name)
                            .withNamespace(namespace)
                            .addToAnnotations(VERSION_ANNOTATION, Long.toString(version))
                            .endMetadata()
                            .withType("Opaque")
                            .withData(data)
                            .build())
                    .create();
            return version;
        }
        long have = versionOf(current);
        if (have > version) {
            return have;
        }
        Map<String, String> before = current.getData() == null ? Map.of() : current.getData();
        if (have == version && Objects.equals(before, data)) {
            return version;
        }
        // The read's resourceVersion rides along, so a write that lands after someone else's is refused with 409
        // rather than overwriting it.
        Secret next = new SecretBuilder(current)
                .editMetadata()
                .addToAnnotations(VERSION_ANNOTATION, Long.toString(version))
                .endMetadata()
                .withData(data)
                .withStringData(null)
                .build();
        client.secrets().inNamespace(namespace).resource(next).update();
        return version;
    }

    static long versionOf(Secret s) {
        Map<String, String> a = s.getMetadata().getAnnotations();
        if (a == null || a.get(VERSION_ANNOTATION) == null) {
            return 0;
        }
        try {
            return Long.parseLong(a.get(VERSION_ANNOTATION));
        } catch (NumberFormatException e) {
            return 0;
        }
    }
}
