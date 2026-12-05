package io.github.lkhun9311.gpuaas.controlapi.key;

import io.fabric8.kubernetes.client.KubernetesClient;
import io.fabric8.kubernetes.client.KubernetesClientBuilder;
import io.github.lkhun9311.gpuaas.controlapi.config.ControlApiProperties;
import org.slf4j.LoggerFactory;
import org.springframework.boot.autoconfigure.condition.ConditionalOnMissingBean;
import org.springframework.context.annotation.Bean;
import org.springframework.context.annotation.Configuration;

@Configuration
public class KeySnapshotConfig {

    @Bean(destroyMethod = "close")
    @ConditionalOnMissingBean
    KubernetesClient kubernetesClient() {
        return new KubernetesClientBuilder().build();
    }

    /** With publishing off the key set stays in the database only, which the tests and a dry run want. */
    @Bean
    @ConditionalOnMissingBean
    KeySnapshotPublisher keySnapshotPublisher(ControlApiProperties props, KubernetesClient client) {
        ControlApiProperties.KeySnapshot ks = props.keySnapshot();
        if (!ks.enabled()) {
            LoggerFactory.getLogger(KeySnapshotConfig.class).warn("key snapshot publishing is off; the gateway gets no keys");
            return KeySnapshotPublisher.DISABLED;
        }
        return new KubernetesSecretPublisher(client, ks.namespace(), ks.secretName());
    }
}
