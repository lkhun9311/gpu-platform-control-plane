package io.github.lkhun9311.gpuaas.billing.run

import io.github.lkhun9311.gpuaas.billing.batch.RateLauncher
import io.github.lkhun9311.gpuaas.billing.batch.RateParams
import io.github.lkhun9311.gpuaas.billing.config.BillingProperties
import io.github.lkhun9311.gpuaas.billing.persistence.InvoiceStore
import io.github.lkhun9311.gpuaas.billing.rating.InvoiceKey
import java.time.Clock
import java.time.Duration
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
 * Such a run then rates every closed UTC day since the tenant's stored start day that no invoice meets, which is how a
 * night that never ran is made up by a later one.
 * Last it rates again every window of those tenants from the last billing.run.retry-open-for whose invoice an earlier
 * run left not final, because the schedule gives a day only its own night and a failed night was otherwise never rated.
 * `--from=<instant> --to=<instant>` rate another window and nothing else, and `--tenant=<name>` (repeatable) narrows
 * the run to those tenants.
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

    /** The tenants a scheduled run did not rate because no start day is known for them. */
    val refused = mutableListOf<String>()

    /** The days a scheduled run could not rate whole because an invoice covers a part of them. */
    val partlyCovered = mutableListOf<Pair<String, LocalDate>>()

    override fun run(args: ApplicationArguments) {
        val scheduled = !args.containsOption("from")
        var planned = plan(args, props, clock)
        val starts = if (scheduled) billingStarts(planned.map { it.key.tenant }) else emptyMap()
        // Only a tenant known to have no start day is left out.
        // One whose start day could not be read goes by the configured day, and is left out when there is none.
        // A day before the start is not owed, and the database would refuse it and fail every night until the first billed day.
        // The database knows no start day when it was the write of the first one that failed, so the configured start
        // stands in for it here; the next run that stores the day rates what was skipped.
        planned = planned.filter {
            val start = (starts[it.key.tenant] ?: props.run.startDay)?.atStartOfDay()?.toInstant(ZoneOffset.UTC)
            it.key.tenant !in refused && !(scheduled && start != null && it.key.from.isBefore(start))
        }
        // The run's own day goes first, so a backlog of earlier windows cannot use up the Pod's deadline before it, and a
        // failure to read that backlog cannot keep the day from being rated.
        launch(if (scheduled) planned.filterNot(::heldByOthers) else planned)
        if (planned.isEmpty()) {
            return
        }
        // Days no run ever attempted come before the retries, oldest first: a retry has had its night, and these have not.
        val missed = try {
            missed(planned, starts)
        } catch (e: Exception) {
            log.error("the days that have no invoice could not be read", e)
            failed++
            emptyList()
        }
        launch(missed)
        val earlier = try {
            owed(args, planned)
        } catch (e: Exception) {
            log.error("the earlier windows that are still open could not be read", e)
            failed++
            emptyList()
        }
        launch(earlier)
    }

    /**
     * The stored start day of each tenant, written from billing.run.start-day for a tenant that has none.
     * A tenant with neither is refused by name and left out.
     * Taking the first night that happens to run as its start would hide every night before it that did not, which is
     * the hole the start day exists to close.
     */
    private fun billingStarts(tenants: List<String>): Map<String, LocalDate> {
        val starts = mutableMapOf<String, LocalDate>()
        for (tenant in tenants) {
            try {
                val start = store.billingStart(tenant) ?: props.run.startDay?.let { store.ensureBillingStart(tenant, it) }
                if (start == null) {
                    log.error("tenant {} has no billing start day; set billing.run.start-day, nothing of it is rated", tenant)
                    refused += tenant
                    failed++
                } else {
                    starts[tenant] = start
                }
            } catch (e: Exception) {
                log.error("the billing start day of tenant {} could not be read", tenant, e)
                failed++
                // With no configured day either, nothing says that the day is owed, and an invoice for it would become the tenant's first day.
                if (props.run.startDay == null) {
                    refused += tenant
                }
            }
        }
        return starts
    }

    /**
     * Whether invoices of other windows already hold all or a part of the run's own day, which then cannot be rated whole.
     * A day they hold in full needs nothing, and a day they hold in part is named and fails the run.
     * When the invoices cannot be read the day is tried, because the database refuses it if it overlaps.
     */
    private fun heldByOthers(params: RateParams): Boolean {
        val key = params.key
        val windows = try {
            store.windowsMeeting(key.tenant, key.from, key.to)
        } catch (e: Exception) {
            log.error("the invoices that meet the day of {} could not be read", key.tenant, e)
            return false
        }
        // An invoice of the day itself is the one this run opens or finishes.
        if (windows.isEmpty() || (key.from to key.to) in windows) {
            return false
        }
        owedDays(key.from, key.to, windows).partlyCovered.forEach { namePartlyCovered(key.tenant, it) }
        return true
    }

    private fun namePartlyCovered(tenant: String, day: LocalDate) {
        log.error("day {} of tenant {} is covered by an invoice only in part; rate the rest of it with --from and --to", day, tenant)
        partlyCovered += tenant to day
        failed++
    }

    /**
     * The closed UTC days from each tenant's start day up to the run's own day that no invoice meets, oldest first.
     * A day that invoices cover only in part is named and fails the run, and is not rated.
     */
    private fun missed(planned: List<RateParams>, starts: Map<String, LocalDate>): List<RateParams> {
        val until = planned.first().key.from
        val out = mutableListOf<RateParams>()
        for (tenant in planned.map { it.key.tenant }) {
            // A tenant whose start day could not be read was already counted as a failure.
            val from = starts[tenant]?.atStartOfDay()?.toInstant(ZoneOffset.UTC) ?: continue
            if (!from.isBefore(until)) {
                continue
            }
            val owed = owedDays(from, until, store.windowsMeeting(tenant, from, until))
            owed.partlyCovered.forEach { namePartlyCovered(tenant, it) }
            out += owed.missing.map { day ->
                val start = day.atStartOfDay().toInstant(ZoneOffset.UTC)
                RateParams(InvoiceKey(tenant, start, start.plus(DAY)), props.run.priceVersion)
            }
        }
        return out.sortedBy { it.key.from }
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

    /** The whole UTC days of a span, sorted by what the invoices that meet the span leave of them. */
    data class OwedDays(val missing: List<LocalDate>, val partlyCovered: List<LocalDate>)

    companion object {
        private val DAY: Duration = Duration.ofDays(1)

        /**
         * Sorts the UTC days of [from, until) by the invoice [windows] that meet them.
         * A day no window meets is missing, and a day the windows meet without holding all of it is partly covered.
         * Rating a partly covered day whole is impossible, because two invoices of one tenant never overlap, and leaving
         * it unnamed would lose the part no invoice holds.
         * [from] and [until] are UTC midnights.
         */
        fun owedDays(from: Instant, until: Instant, windows: List<Pair<Instant, Instant>>): OwedDays {
            val missing = mutableListOf<LocalDate>()
            val partly = mutableListOf<LocalDate>()
            val sorted = windows.sortedBy { it.first }
            var day = from
            while (day.isBefore(until)) {
                val end = day.plus(DAY)
                val meeting = sorted.filter { it.first.isBefore(end) && it.second.isAfter(day) }
                // The windows of one tenant never overlap, so walking them in order finds the first instant none holds.
                var held = day
                for (w in meeting) {
                    if (w.first.isAfter(held)) {
                        break
                    }
                    held = maxOf(held, w.second)
                }
                when {
                    meeting.isEmpty() -> missing += LocalDate.ofInstant(day, ZoneOffset.UTC)
                    held.isBefore(end) -> partly += LocalDate.ofInstant(day, ZoneOffset.UTC)
                }
                day = end
            }
            return OwedDays(missing, partly)
        }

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
