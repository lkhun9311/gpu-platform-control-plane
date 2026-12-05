package io.github.lkhun9311.gpuaas.controlapi;

import org.springframework.boot.SpringApplication;
import org.springframework.boot.autoconfigure.SpringBootApplication;
import org.springframework.boot.context.properties.ConfigurationPropertiesScan;
import org.springframework.scheduling.annotation.EnableScheduling;

/**
 * The control API: tenants, API keys, the usage ledger and the audit log.
 *
 * <p>It is on the control path only.
 * The gateway reads keys from a Secret this service writes, and this service reads usage from the gateway's ledger, so
 * no inference request waits on it and none fails when it is down.
 */
@SpringBootApplication
@EnableScheduling
@ConfigurationPropertiesScan
public class ControlApiApplication {
    public static void main(String[] args) {
        SpringApplication.run(ControlApiApplication.class, args);
    }
}
