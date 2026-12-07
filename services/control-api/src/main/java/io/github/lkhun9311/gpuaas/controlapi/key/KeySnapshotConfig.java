package io.github.lkhun9311.gpuaas.controlapi.key;

import io.fabric8.kubernetes.client.KubernetesClient;
import io.fabric8.kubernetes.client.KubernetesClientBuilder;
import io.github.lkhun9311.gpuaas.controlapi.config.ControlApiProperties;
import io.micrometer.observation.ObservationRegistry;
import io.micrometer.tracing.Tracer;
import io.micrometer.tracing.propagation.Propagator;
import org.slf4j.LoggerFactory;
import org.springframework.beans.factory.ObjectProvider;
import org.springframework.boot.autoconfigure.condition.ConditionalOnMissingBean;
import org.springframework.context.annotation.Bean;
import org.springframework.context.annotation.Configuration;

@Configuration
public class KeySnapshotConfig {

    /** With tracing off there is no tracer to read, so the client is built exactly as it was before tracing existed. */
    @Bean(destroyMethod = "close")
    @ConditionalOnMissingBean
    KubernetesClient kubernetesClient(ObjectProvider<Tracer> tracer, ObjectProvider<Propagator> propagator) {
        Tracer t = tracer.getIfAvailable();
        Propagator p = propagator.getIfAvailable();
        KubernetesClientBuilder b = new KubernetesClientBuilder();
        if (t != null && p != null && t != Tracer.NOOP) {
            b.withHttpClientBuilderConsumer(h -> h.addOrReplaceInterceptor(TraceContextInterceptor.NAME,
                    new TraceContextInterceptor(t, p)));
        }
        return b.build();
    }

    /** With publishing off the key set stays in the database only, which the tests and a dry run want. */
    @Bean
    @ConditionalOnMissingBean
    KeySnapshotPublisher keySnapshotPublisher(ControlApiProperties props, KubernetesClient client,
            ObservationRegistry observations) {
        ControlApiProperties.KeySnapshot ks = props.keySnapshot();
        if (!ks.enabled()) {
            LoggerFactory.getLogger(KeySnapshotConfig.class).warn("key snapshot publishing is off; the gateway gets no keys");
            return KeySnapshotPublisher.DISABLED;
        }
        return new KubernetesSecretPublisher(client, ks.namespace(), ks.secretName(), observations);
    }
}
