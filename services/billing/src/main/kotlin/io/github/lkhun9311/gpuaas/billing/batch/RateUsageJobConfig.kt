package io.github.lkhun9311.gpuaas.billing.batch

import io.github.lkhun9311.gpuaas.billing.config.BillingProperties
import io.github.lkhun9311.gpuaas.billing.controlapi.ControlApiUsage
import io.github.lkhun9311.gpuaas.billing.fx.FxRates
import io.github.lkhun9311.gpuaas.billing.fx.Krw
import io.github.lkhun9311.gpuaas.billing.persistence.InvoiceStore
import io.github.lkhun9311.gpuaas.billing.rating.GpuMeterSource
import io.github.lkhun9311.gpuaas.billing.rating.GpuPriceSource
import io.github.lkhun9311.gpuaas.billing.rating.GpuRater
import io.github.lkhun9311.gpuaas.billing.rating.GpuRating
import io.github.lkhun9311.gpuaas.billing.rating.InvoiceKey
import io.github.lkhun9311.gpuaas.billing.rating.MeteredRow
import io.github.lkhun9311.gpuaas.billing.rating.Money
import io.github.lkhun9311.gpuaas.billing.rating.RatedLine
import io.github.lkhun9311.gpuaas.billing.rating.ReconcileStatus
import io.github.lkhun9311.gpuaas.billing.rating.TokenPriceSource
import io.github.lkhun9311.gpuaas.billing.rating.TokenRater
import io.github.lkhun9311.gpuaas.billing.rating.UsageTotals
import io.github.lkhun9311.gpuaas.billing.rating.reconcile
import java.math.BigDecimal
import java.time.Clock
import java.time.Duration
import java.time.Instant
import org.springframework.batch.core.ExitStatus
import org.springframework.batch.core.Job
import org.springframework.batch.core.JobParameters
import org.springframework.batch.core.JobParametersBuilder
import org.springframework.batch.core.JobParametersInvalidException
import org.springframework.batch.core.JobParametersValidator
import org.springframework.batch.core.Step
import org.springframework.batch.core.StepExecution
import org.springframework.batch.core.configuration.annotation.StepScope
import org.springframework.batch.core.job.builder.JobBuilder
import org.springframework.batch.core.repository.JobRepository
import org.springframework.batch.core.step.builder.StepBuilder
import org.springframework.batch.item.ItemProcessor
import org.springframework.batch.item.ItemStreamReader
import org.springframework.batch.item.ItemWriter
import org.springframework.batch.repeat.RepeatStatus
import org.springframework.beans.factory.annotation.Value
import org.springframework.context.annotation.Bean
import org.springframework.context.annotation.Configuration
import org.springframework.transaction.PlatformTransactionManager
import org.springframework.transaction.TransactionDefinition
import org.springframework.transaction.support.TransactionTemplate

/** The job's identifying parameters; together they name one JobInstance, and so one invoice attempt. */
data class RateParams(val key: InvoiceKey, val priceVersion: Long) {
    fun toJobParameters(): JobParameters = JobParametersBuilder()
        .addString(TENANT, key.tenant)
        .addString(FROM, key.from.toString())
        .addString(TO, key.to.toString())
        .addLong(PRICE_VERSION, priceVersion)
        .toJobParameters()

    companion object {
        const val TENANT = "tenant"
        const val FROM = "windowFrom"
        const val TO = "windowTo"
        const val PRICE_VERSION = "priceVersion"

        fun of(p: JobParameters): RateParams {
            val tenant = p.getString(TENANT) ?: throw JobParametersInvalidException("$TENANT is required")
            val from = p.getString(FROM) ?: throw JobParametersInvalidException("$FROM is required")
            val to = p.getString(TO) ?: throw JobParametersInvalidException("$TO is required")
            val version = p.getLong(PRICE_VERSION) ?: throw JobParametersInvalidException("$PRICE_VERSION is required")
            return try {
                RateParams(InvoiceKey(tenant, Instant.parse(from), Instant.parse(to)), version)
            } catch (e: RuntimeException) {
                throw JobParametersInvalidException("invalid window or tenant: ${e.message}")
            }
        }
    }
}

class InvoiceMismatchException(key: InvoiceKey, billed: UsageTotals, metered: UsageTotals) :
    RuntimeException("invoice $key does not reconcile: billed $billed, metered $metered")

class InvoiceNotOpenException(message: String) : RuntimeException(message)

class NoFxRateException(message: String) : RuntimeException(message)

/** The control API could not vouch that its ledger held the whole window, so the invoice stays open. */
class LedgerIncompleteException(message: String) : RuntimeException(message)

/** The GPU meter's ledger cannot show what was held in the whole window, so the invoice stays open. */
class GpuLedgerIncompleteException(message: String) : RuntimeException(message)

/** Some lines carry a zero the ledger does not establish, so the invoice stays open. */
class UncountedUsageException(message: String) : RuntimeException(message)

/**
 * rateUsageJob: open the invoice, rate the window's rows into lines, reconcile the lines with the ledger's totals.
 *
 * What a run with the same parameters does, which the JobRepository in billing's database decides:
 * - after COMPLETED, the launch is refused (JobInstanceAlreadyCompleteException) and nothing is read or written;
 * - after FAILED in the rate step, it restarts that step from the cursor of its last committed chunk;
 * - after FAILED in the reconcile step (a MISMATCH, an incomplete ledger, lines with no engine count, or no exchange
 *   rate), it re-rates the whole window, because a late row is the likeliest cause and only a fresh read can add it;
 *   the upsert makes the re-rating write each line once, so lines with no engine count, and a gap in the ledger, keep
 *   the invoice open until an administrator settles them at the control API;
 * - after a runner died between finalizing the invoice and recording COMPLETED, the released execution's restart finds
 *   the invoice final at the same price version and ends COMPLETED without touching it.
 */
@Configuration
class RateUsageJobConfig(
    private val jobs: JobRepository,
    private val tx: PlatformTransactionManager,
    private val props: BillingProperties,
) {

    @Bean
    fun clock(): Clock = Clock.systemUTC()

    @Bean
    fun rateParamsValidator(clock: Clock): JobParametersValidator = JobParametersValidator { p ->
        val params = RateParams.of(p ?: throw JobParametersInvalidException("no parameters"))
        val settled = clock.instant().minus(props.rating.settleAfter)
        if (params.key.to.isAfter(settled)) {
            throw JobParametersInvalidException(
                "window ${params.key} has not settled: it may be rated from ${params.key.to.plus(props.rating.settleAfter)}",
            )
        }
        // The control API refuses a longer window, so asking for one would only fail later, mid-job.
        if (Duration.between(params.key.from, params.key.to) > MAX_WINDOW) {
            throw JobParametersInvalidException("window ${params.key} is longer than $MAX_WINDOW")
        }
    }

    @Bean
    fun rateUsageJob(
        rateParamsValidator: JobParametersValidator,
        openInvoice: Step,
        rateGpuTime: Step,
        rateUsage: Step,
        reconcileInvoice: Step,
    ): Job =
        JobBuilder(JOB, jobs)
            .validator(rateParamsValidator)
            .start(openInvoice)
            .on(ALREADY_FINAL).end()
            // Named, because the catch-all below would otherwise carry a refused invoice on into rating.
            .from(openInvoice).on(ExitStatus.FAILED.exitCode).fail()
            // GPU time goes first: a window the meter cannot vouch for is refused before a token row is read.
            .from(openInvoice).on("*").to(rateGpuTime)
            .next(rateUsage)
            .next(reconcileInvoice)
            .end()
            .build()

    /**
     * Rates the window's GPU time from the meter's ledger, or refuses the window.
     *
     * With no meter configured it does nothing, and the invoice then carries no GPU figure.
     * A refusal leaves the invoice OPEN and is recorded as INCOMPLETE with every reason, committed on its own because
     * the exception that fails the step rolls the step's transaction back.
     * Otherwise the invoice's GPU lines are replaced with the ones just rated, so a rerun writes nothing twice.
     */
    @Bean
    fun rateGpuTime(store: InvoiceStore, meter: GpuMeterSource, gpuPrices: GpuPriceSource): Step = StepBuilder("rateGpuTime", jobs)
        .tasklet({ _, chunk ->
            val p = RateParams.of(chunk.stepContext.stepExecution.jobParameters)
            if (meter.configured) {
                when (val rating = GpuRater.rate(p.key, meter.read(p.key), gpuPrices.prices(p.priceVersion))) {
                    is GpuRating.Rated -> store.replaceGpuRating(p.key, p.priceVersion, rating)
                    is GpuRating.Refused -> {
                        val shown = rating.reasons.take(MAX_REASONS).joinToString("; ")
                        val more = (rating.reasons.size - MAX_REASONS).takeIf { it > 0 }?.let { "; and $it more" }.orEmpty()
                        val reason = "GPU time cannot be rated: $shown$more"
                        TransactionTemplate(tx).apply { propagationBehavior = TransactionDefinition.PROPAGATION_REQUIRES_NEW }.executeWithoutResult {
                            // No token row was compared in this attempt, so both sides carry what the invoice holds.
                            val billed = store.billedTotals(p.key)
                            store.recordIncomplete(p.key, billed, billed, reason)
                            store.setStatus(p.key, ReconcileStatus.OPEN)
                        }
                        throw GpuLedgerIncompleteException("invoice ${p.key} left open: $reason")
                    }
                }
            } else {
                // GPU lines of an earlier attempt were rated from a ledger that may have learned more since.
                // Without a meter they cannot be rated again, and the invoice is not made final on them.
                check(store.gpuRating(p.key) == null) {
                    "invoice ${p.key} holds GPU lines of an earlier attempt and no GPU meter is configured to rate them again"
                }
            }
            RepeatStatus.FINISHED
        }, tx)
        // Every attempt reads the meter again: its rows for a closed window can still gain a finish.
        .allowStartIfComplete(true)
        .build()

    @Bean
    fun openInvoice(store: InvoiceStore, prices: TokenPriceSource, meter: GpuMeterSource): Step = StepBuilder("openInvoice", jobs)
        .tasklet({ contribution, chunk ->
            val p = RateParams.of(chunk.stepContext.stepExecution.jobParameters)
            // Refused here, before any row is read, rather than discovered at the first unpriced row.
            check(prices.prices(p.priceVersion).isNotEmpty()) { "price table version ${p.priceVersion} lists no model" }
            var inv = store.open(p.key, p.priceVersion)
            // The invoice row is written before any line, so an attempt that failed before its first line, such as one
            // that met a model the version does not list, leaves the window bound to a version nothing was rated at.
            // That version can no longer gain the price and no other version would be accepted, so an invoice with no
            // line follows the version asked for; one with a line keeps its version, because its lines are priced by it.
            // An invoice with GPU lines moves only when the meter is there to rate them again in the next step.
            if (inv.priceVersion != p.priceVersion &&
                store.repin(p.key, inv.priceVersion, p.priceVersion, gpuRatedAgain = meter.configured)
            ) {
                inv = store.find(p.key) ?: error("invoice ${p.key} vanished after it was moved to version ${p.priceVersion}")
            }
            if (inv.priceVersion != p.priceVersion) {
                throw InvoiceNotOpenException("invoice ${p.key} is rated with price version ${inv.priceVersion}, not ${p.priceVersion}")
            }
            if (inv.final) {
                // Final at this price version means an earlier attempt finished the work and died before Batch recorded
                // it; the job ends COMPLETED and the invoice, which the database would refuse to change anyway, is left.
                contribution.exitStatus = ExitStatus(ALREADY_FINAL)
            }
            RepeatStatus.FINISHED
        }, tx)
        // Every attempt checks again that the invoice is still open and on the same price version.
        .allowStartIfComplete(true)
        .build()

    @Bean
    fun rateUsage(
        reader: ItemStreamReader<MeteredRow>,
        processor: ItemProcessor<MeteredRow, RatedLine>,
        writer: ItemWriter<RatedLine>,
    ): Step = StepBuilder("rateUsage", jobs)
        .chunk<MeteredRow, RatedLine>(props.rating.chunkSize, tx)
        .reader(reader)
        .processor(processor)
        .writer(writer)
        // Re-run after a completed rating, so a restart after MISMATCH reads the window again (see the class comment).
        .allowStartIfComplete(true)
        .build()

    @Bean
    @StepScope
    fun usageRowReader(usage: ControlApiUsage, @Value("#{stepExecution}") step: StepExecution): ItemStreamReader<MeteredRow> =
        UsageRowReader(usage, RateParams.of(step.jobParameters).key)

    @Bean
    @StepScope
    fun ratingProcessor(
        prices: TokenPriceSource,
        @Value("#{stepExecution}") step: StepExecution,
    ): ItemProcessor<MeteredRow, RatedLine> {
        val version = RateParams.of(step.jobParameters).priceVersion
        // The count goes into the step's ExecutionContext because the job is a short-lived process with no metrics
        // exporter, and the context is what Spring Batch writes to its tables.
        // It is at least once: a chunk rolled back and rated again on restart counts its rows again, which can only
        // overstate how many legacy rows were zeroed, never hide one.
        val rater = TokenRater(version, prices.prices(version)) { reason ->
            val key = "${TokenRater.ZEROED_TOKENS_KEY}.$reason"
            step.executionContext.putLong(key, step.executionContext.getLong(key, 0L) + 1L)
        }
        return ItemProcessor { rater.rate(it) }
    }

    @Bean
    @StepScope
    fun invoiceLineWriter(store: InvoiceStore, @Value("#{stepExecution}") step: StepExecution): ItemWriter<RatedLine> {
        val p = RateParams.of(step.jobParameters)
        return ItemWriter { chunk -> store.upsertLinesAt(p.key, p.priceVersion, chunk.items) }
    }

    @Bean
    fun reconcileInvoice(store: InvoiceStore, usage: ControlApiUsage, fx: FxRates, meter: GpuMeterSource): Step = StepBuilder("reconcileInvoice", jobs)
        .tasklet({ _, chunk ->
            val params = RateParams.of(chunk.stepContext.stepExecution.jobParameters)
            val key = params.key
            val billed = store.billedTotals(key)
            val answer = usage.totals(key)
            val metered = answer.totals
            // A gap decision counts only for a window the ledger does not prove, so a proven one is never SETTLED by it.
            val gapDecisions = if (reaches(answer.ingestedThrough, key) || !reaches(answer.settledThrough, key)) {
                emptyList()
            } else {
                answer.settlements.filter { it.gap != null }
            }
            val incomplete = if (gapDecisions.isNotEmpty()) null else when (val through = answer.ingestedThrough) {
                null -> "the control API reports no ingested-through time, so its ledger may lack rows of any age"
                else -> if (through.isBefore(key.to)) "the control API's ledger is complete only through $through, before the window's end ${key.to}" else null
            }
            if (incomplete != null) {
                // Recorded on its own, as a MISMATCH is, and the invoice stays OPEN: the job fails without a terminal
                // state, so a later launch with the same parameters re-rates the window once the ledger has caught up.
                TransactionTemplate(tx).apply { propagationBehavior = TransactionDefinition.PROPAGATION_REQUIRES_NEW }.executeWithoutResult {
                    store.lockReconciled(key, params.priceVersion, billed)
                    store.recordIncomplete(key, billed, metered, incomplete)
                    store.setStatus(key, ReconcileStatus.OPEN)
                }
                throw LedgerIncompleteException("invoice $key left open: $incomplete")
            }
            val uncounted = store.linesNeedingAnEngineCount(key)
            // Only a decision on exactly this many lines: the ledger is append-only, so the same number is the same requests.
            val lineDecision = answer.settlements.firstOrNull { uncounted > 0 && it.uncountedRequests == uncounted }
            if (uncounted > 0 && lineDecision == null) {
                // Rated at zero, these lines would make a final invoice that reads as exact while it bills nothing for
                // requests that were served; it stays OPEN, recorded as INCOMPLETE, until the rows are resolved.
                val reason = "$uncounted lines carry no engine token count (estimated, unknown on a served request, or no " +
                    "accuracy sent), so their zero amount is not established"
                TransactionTemplate(tx).apply { propagationBehavior = TransactionDefinition.PROPAGATION_REQUIRES_NEW }.executeWithoutResult {
                    store.recordIncomplete(key, billed, metered, reason)
                    store.setStatus(key, ReconcileStatus.OPEN)
                }
                throw UncountedUsageException("invoice $key left open: $reason")
            }
            val decisions = gapDecisions + listOfNotNull(lineDecision)
            val adjustment = decisions.sumOf { it.adjustmentUsd }
            val matched = reconcile(billed, metered)
            val outcome = if (matched == ReconcileStatus.RECONCILED && decisions.isNotEmpty()) ReconcileStatus.SETTLED else matched
            // Committed on its own, because the exception below rolls back this step's transaction and the record of a
            // MISMATCH must survive it.
            TransactionTemplate(tx).apply { propagationBehavior = TransactionDefinition.PROPAGATION_REQUIRES_NEW }.executeWithoutResult {
                // A comparison another run has overtaken says nothing about the invoice as it is now, so it is not recorded.
                store.lockReconciled(key, params.priceVersion, billed)
                val relied = if (outcome == ReconcileStatus.SETTLED) "settled by decisions ${decisions.map { it.id }}" else null
                store.recordReconciliation(key, outcome, billed, metered, relied)
                // SETTLED is written only with the decisions themselves, when the invoice becomes final below.
                store.setStatus(key, if (outcome == ReconcileStatus.SETTLED) ReconcileStatus.OPEN else outcome)
            }
            if (outcome == ReconcileStatus.MISMATCH) {
                throw InvoiceMismatchException(key, billed, metered)
            }
            // Checked again, because the lock above ended with its own transaction.
            store.lockReconciled(key, params.priceVersion, billed)
            // Read under the lock just taken, which the GPU rating's writer takes too, so it cannot change before the commit.
            val gpu = store.gpuRating(key)
            if (meter.configured && gpu == null) {
                // The GPU step ran before this one in the same job, so this is a rating another run removed.
                throw GpuLedgerIncompleteException("invoice $key has no GPU rating although a GPU meter is configured")
            }
            val exact = store.exactAmount(key) + adjustment + (gpu?.usdExact ?: BigDecimal.ZERO)
            val payable = Money.payable(exact)
            val date = Krw.rateDateFor(key.to)
            val rate = fx.latestOnOrBefore(date) ?: throw NoFxRateException("no USD/KRW rate stored on or before $date")
            if (Duration.between(rate.rateDate.atStartOfDay(), date.atStartOfDay()) > props.fx.maxRateAge) {
                throw NoFxRateException("the latest USD/KRW rate on or before $date is from ${rate.rateDate}, older than ${props.fx.maxRateAge}")
            }
            store.finalize(key, billed, exact, payable, rate.id, Krw.display(payable, rate), decisions, gpu)
            RepeatStatus.FINISHED
        }, tx)
        .build()

    companion object {
        const val JOB = "rateUsageJob"
        const val ALREADY_FINAL = "ALREADY_FINAL"

        /** How many reasons of a GPU refusal one record spells out; a setting, not a measurement. */
        const val MAX_REASONS = 20
        val MAX_WINDOW: Duration = Duration.ofDays(31)

        private fun reaches(through: Instant?, key: InvoiceKey) = through != null && !through.isBefore(key.to)
    }
}
