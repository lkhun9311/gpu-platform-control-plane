package io.github.lkhun9311.gpuaas.billing

import kotlin.system.exitProcess
import org.springframework.boot.SpringApplication
import org.springframework.boot.autoconfigure.SpringBootApplication
import org.springframework.boot.context.properties.ConfigurationPropertiesScan
import org.springframework.boot.runApplication

@SpringBootApplication
@ConfigurationPropertiesScan
class BillingApplication

fun main(args: Array<String>) {
    val ctx = runApplication<BillingApplication>(*args)
    // A rating run is a Kubernetes Job: it must end, and its exit code is how the Job learns whether every tenant was rated.
    if (ctx.environment.getProperty("billing.run.enabled") == "true") {
        exitProcess(SpringApplication.exit(ctx))
    }
}
