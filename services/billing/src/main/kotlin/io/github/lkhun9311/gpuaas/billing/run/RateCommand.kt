package io.github.lkhun9311.gpuaas.billing.run

import io.github.lkhun9311.gpuaas.billing.batch.RateLauncher
import io.github.lkhun9311.gpuaas.billing.batch.RateParams
import io.github.lkhun9311.gpuaas.billing.config.BillingProperties
import io.github.lkhun9311.gpuaas.billing.rating.InvoiceKey
import java.time.Clock
import java.time.LocalDate
import java.time.ZoneOffset
import org.slf4j.LoggerFactory
import org.springframework.batch.core.BatchStatus
import org.springframework.batch.core.repository.JobInstanceAlreadyCompleteException
import org.springframework.boot.ApplicationArguments
import org.springframework.boot.ApplicationRunner
import org.springframework.boot.ExitCodeGenerator
import org.springframework.boot.autoconfigure.condition.ConditionalOnProperty
import org.springframework.stereotype.Component

/**
 * The CronJob's entry: rate the previous whole UTC day for every configured tenant, then exit.
 *
 * A tenant whose day is already rated counts as done, so a repeated or overlapping trigger is harmless.
 * A tenant whose last attempt failed is restarted by the same launch, because the parameters name the same JobInstance.
 * A tenant whose last attempt died while STARTED is released first by [RateLauncher], under the condition it states.
 * The process exits non-zero if any tenant's job did not complete, so the Kubernetes Job records a failure and retries.
 */
@Component
@ConditionalOnProperty("billing.run.enabled", havingValue = "true")
class RateCommand(
    private val launcher: RateLauncher,
    private val props: BillingProperties,
    private val clock: Clock,
) : ApplicationRunner, ExitCodeGenerator {

    private val log = LoggerFactory.getLogger(javaClass)
    private var failed = 0

    override fun run(args: ApplicationArguments) {
        check(props.run.tenants.isNotEmpty()) { "billing.run.tenants is empty, so this run would rate nothing" }
        check(props.run.priceVersion > 0) { "billing.run.price-version is not set" }
        val today = LocalDate.now(clock.withZone(ZoneOffset.UTC))
        val from = today.minusDays(1).atStartOfDay().toInstant(ZoneOffset.UTC)
        val to = today.atStartOfDay().toInstant(ZoneOffset.UTC)
        for (tenant in props.run.tenants) {
            val params = RateParams(InvoiceKey(tenant, from, to), props.run.priceVersion)
            try {
                val exec = launcher.launch(params)
                log.info("rateUsageJob {} ended {}", params, exec.status)
                if (exec.status != BatchStatus.COMPLETED) {
                    failed++
                }
            } catch (e: JobInstanceAlreadyCompleteException) {
                log.info("rateUsageJob {} already completed; nothing to do", params)
            } catch (e: Exception) {
                log.error("rateUsageJob {} could not be launched", params, e)
                failed++
            }
        }
    }

    override fun getExitCode(): Int = if (failed == 0) 0 else 1
}
