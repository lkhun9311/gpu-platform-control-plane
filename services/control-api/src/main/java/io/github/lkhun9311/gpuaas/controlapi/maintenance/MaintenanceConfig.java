package io.github.lkhun9311.gpuaas.controlapi.maintenance;

import io.github.lkhun9311.gpuaas.controlapi.maintenance.port.MaintenanceStore;
import io.github.lkhun9311.gpuaas.controlapi.maintenance.port.Nodes;
import java.util.concurrent.Executors;
import java.util.concurrent.ScheduledExecutorService;
import java.util.concurrent.TimeUnit;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;
import org.springframework.boot.autoconfigure.condition.ConditionalOnProperty;
import org.springframework.boot.context.properties.EnableConfigurationProperties;
import org.springframework.context.SmartLifecycle;
import org.springframework.context.annotation.Bean;
import org.springframework.context.annotation.Configuration;

@Configuration
@EnableConfigurationProperties(MaintenanceProperties.class)
class MaintenanceConfig {

    @Bean
    @ConditionalOnProperty(prefix = "control-api.node-maintenance", name = "enabled", havingValue = "true")
    Loop maintenanceLoop(Nodes nodes, MaintenanceStore store, MaintenanceProperties props) {
        return new Loop(new MaintenanceReconciler(nodes, store, props), props);
    }

    /**
     * Runs the reconciler for as long as the Spring context runs, on a thread of its own.
     * Spring's scheduler has one thread, which the usage pull and the key snapshot share, and a long drain would hold both up.
     */
    static class Loop implements SmartLifecycle {

        private static final Logger log = LoggerFactory.getLogger(Loop.class);

        private final MaintenanceReconciler reconciler;
        private final MaintenanceProperties props;
        private volatile ScheduledExecutorService executor;

        Loop(MaintenanceReconciler reconciler, MaintenanceProperties props) {
            this.reconciler = reconciler;
            this.props = props;
        }

        @Override
        public void start() {
            ScheduledExecutorService e = Executors.newSingleThreadScheduledExecutor(r -> {
                Thread t = new Thread(r, "node-maintenance");
                t.setDaemon(true);
                return t;
            });
            long every = props.interval().toMillis();
            e.scheduleWithFixedDelay(this::pass, every, every, TimeUnit.MILLISECONDS);
            executor = e;
        }

        private void pass() {
            try {
                reconciler.reconcile();
            } catch (Exception e) {
                // The executor drops a task that throws, so a database outage would otherwise end the loop for good.
                log.warn("the pass over node maintenances failed; the next one tries again", e);
            }
        }

        /** A pass cut short leaves its maintenances open, and any replica's next pass goes on with them. */
        @Override
        public void stop() {
            ScheduledExecutorService e = executor;
            if (e != null) {
                e.shutdownNow();
            }
            executor = null;
        }

        @Override
        public boolean isRunning() {
            return executor != null;
        }
    }
}
