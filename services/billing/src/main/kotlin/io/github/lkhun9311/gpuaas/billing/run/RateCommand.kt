package io.github.lkhun9311.gpuaas.billing.run

import io.github.lkhun9311.gpuaas.billing.batch.RateLauncher
import io.github.lkhun9311.gpuaas.billing.batch.RateParams
import io.github.lkhun9311.gpuaas.billing.config.BillingProperties
import io.github.lkhun9311.gpuaas.billing.persistence.InvoiceStore
import io.github.lkhun9311.gpuaas.billing.rating.InvoiceKey
import java.time.Clock
import java.time.Instant
import java.time.LocalDate
import java.time.ZoneOffset
import java.time.format.DateTimeParseException
import org.slf4j.LoggerFactory
import org.springframework.batch.core.BatchStatus
import org.springframework.batch.core.repository.JobInstanceAlreadyCompleteException
import org.springframework.boot.ApplicationArguments
import org.springframework.boot.ApplicationRunner
import org.springframework.boot.ExitCodeGenerator
import org.springframework.boot.autoconfigure.condition.ConditionalOnProperty
import org.springframework.stereotype.Component

/**
 * The CronJob's entry: rate one window for each tenant, then exit.
 *
 * With no arguments the window is the previous whole UTC day and the tenants are billing.run.tenants.
 * Such a run then rates again every window of those tenants from the last billing.run.retry-open-for whose invoice an
 * earlier run left not final, because the schedule gives a day only its own night and a failed night was otherwise
 * never rated; a day with no invoice at all, which no run attempted, is still rated by hand.
 * `--from=<instant> --to=<instant>` rate another window, so a day the schedule missed can be rated by hand, and
 * `--tenant=<name>` (repeatable) narrows the run to those tenants.
 * A tenant whose window is already rated counts as done, so a repeated or overlapping trigger is harmless.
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
    private val store: InvoiceStore,
) : ApplicationRunner, ExitCodeGenerator {

    private val log = LoggerFactory.getLogger(javaClass)
    private var failed = 0

    override fun run(args: ApplicationArguments) {
        val planned = plan(args, props, clock)
        // The run's own day goes first, so a backlog of earlier windows cannot use up the Pod's deadline before it, and a
        // failure to read that backlog cannot keep the day from being rated.
        launch(planned)
        val earlier = try {
            owed(args, planned)
        } catch (e: Exception) {
            log.error("the earlier windows that are still open could not be read", e)
            failed++
            emptyList()
        }
        launch(earlier)
    }

    private fun launch(jobs: List<RateParams>) {
        for (params in jobs) {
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

    /**
     * The earlier windows a scheduled run rates again after its own day, oldest first: those of the planned tenants whose invoice is not
     * final.
     * A run with an explicit window rates that window only, so an operator's repair does what it was asked and no more.
     */
    private fun owed(args: ApplicationArguments, planned: List<RateParams>): List<RateParams> {
        if (args.containsOption("from") || props.run.retryOpenFor.isZero) {
            return emptyList()
        }
        val day = planned.first().key
        return store.notFinal(planned.map { it.key.tenant }, day.from.minus(props.run.retryOpenFor), day.from)
            // Lines stay at the version they were rated at, so a window that holds some is finished at that version.
            .map { (key, ratedAt) -> RateParams(key, ratedAt ?: props.run.priceVersion) }
    }

    companion object {
        /**
         * The jobs a run launches.
         * A half-given window is refused rather than completed from the clock, because a guessed bound rates a window
         * nobody asked for.
         */
        fun plan(args: ApplicationArguments, props: BillingProperties, clock: Clock): List<RateParams> {
            check(props.run.priceVersion > 0) { "billing.run.price-version is not set" }
            val from = single(args, "from")
            val to = single(args, "to")
            require((from == null) == (to == null)) { "--from and --to go together; give both or neither" }
            val window = if (from != null && to != null) {
                instant("from", from) to instant("to", to)
            } else {
                val today = LocalDate.now(clock.withZone(ZoneOffset.UTC))
                today.minusDays(1).atStartOfDay().toInstant(ZoneOffset.UTC) to today.atStartOfDay().toInstant(ZoneOffset.UTC)
            }
            val tenants = args.getOptionValues("tenant")?.takeIf { it.isNotEmpty() } ?: props.run.tenants
            require(tenants.isNotEmpty()) { "no tenant: set billing.run.tenants or pass --tenant" }
            return tenants.map { RateParams(InvoiceKey(it, window.first, window.second), props.run.priceVersion) }
        }

        private fun single(args: ApplicationArguments, name: String): String? {
            val v = args.getOptionValues(name) ?: return null
            require(v.size == 1) { "--$name is given ${v.size} times" }
            return v[0]
        }

        private fun instant(name: String, v: String): Instant = try {
            Instant.parse(v)
        } catch (e: DateTimeParseException) {
            throw IllegalArgumentException("--$name=$v is not an ISO-8601 instant such as 2026-12-01T00:00:00Z")
        }
    }
}
