package io.github.lkhun9311.gpuaas.billing.persistence

import io.github.lkhun9311.gpuaas.billing.fx.FxRate
import io.github.lkhun9311.gpuaas.billing.fx.FxRates
import io.github.lkhun9311.gpuaas.billing.rating.GapRef
import io.github.lkhun9311.gpuaas.billing.rating.GpuPriceSource
import io.github.lkhun9311.gpuaas.billing.rating.GpuRater
import io.github.lkhun9311.gpuaas.billing.rating.GpuRating
import io.github.lkhun9311.gpuaas.billing.rating.InvoiceKey
import io.github.lkhun9311.gpuaas.billing.rating.RatedLine
import io.github.lkhun9311.gpuaas.billing.rating.ReconcileStatus
import io.github.lkhun9311.gpuaas.billing.rating.Settlement
import io.github.lkhun9311.gpuaas.billing.rating.TokenPrice
import io.github.lkhun9311.gpuaas.billing.rating.TokenPriceSource
import io.github.lkhun9311.gpuaas.billing.rating.UnknownPriceVersionException
import io.github.lkhun9311.gpuaas.billing.rating.UsageTotals
import java.math.BigDecimal
import java.sql.ResultSet
import java.time.Instant
import java.time.LocalDate
import java.time.OffsetDateTime
import java.time.ZoneOffset
import org.springframework.jdbc.core.JdbcTemplate
import org.springframework.jdbc.core.simple.JdbcClient
import org.springframework.stereotype.Repository
import org.springframework.transaction.annotation.Transactional

@Repository
class JdbcTokenPriceSource(private val jdbc: JdbcClient) : TokenPriceSource {
    override fun prices(version: Long): List<TokenPrice> {
        val known = jdbc.sql("SELECT count(*) FROM token_price_versions WHERE version = ?").param(version)
            .query(Long::class.java).single()
        if (known == 0L) {
            throw UnknownPriceVersionException(version)
        }
        return jdbc.sql("SELECT model, input_usd_per_mtok, output_usd_per_mtok FROM token_prices WHERE version = ? ORDER BY model")
            .param(version)
            .query { rs, _ -> TokenPrice(rs.getString(1), rs.getBigDecimal(2), rs.getBigDecimal(3)) }
            .list()
    }
}

@Repository
class JdbcFxRates(private val jdbc: JdbcClient) : FxRates {
    override fun latestOnOrBefore(date: LocalDate): FxRate? =
        jdbc.sql(
            """
            SELECT id, rate_date, version, krw_per_usd, source, source_date FROM fx_rates
            WHERE base = 'USD' AND quote = 'KRW' AND rate_date <= ?
            ORDER BY rate_date DESC, version DESC LIMIT 1""",
        ).param(date).query(::fxRate).optional().orElse(null)

    override fun byId(id: Long): FxRate =
        jdbc.sql("SELECT id, rate_date, version, krw_per_usd, source, source_date FROM fx_rates WHERE id = ?")
            .param(id).query(::fxRate).single()

    private fun fxRate(rs: ResultSet, @Suppress("UNUSED_PARAMETER") i: Int) = FxRate(
        rs.getLong(1), rs.getObject(2, LocalDate::class.java), rs.getInt(3), rs.getBigDecimal(4), rs.getString(5),
        rs.getObject(6, LocalDate::class.java),
    )
}

/** An invoice as stored, with the figures set once it is final. */
data class Invoice(
    val key: InvoiceKey,
    val priceVersion: Long,
    val status: ReconcileStatus,
    val final: Boolean,
    val totals: UsageTotals?,
    val amountUsdExact: BigDecimal?,
    val totalUsd: BigDecimal?,
    val fxRateId: Long?,
    val totalKrw: BigDecimal?,
)

data class ModelSubtotal(val model: String, val lines: Long, val inputTokens: Long, val outputTokens: Long, val usd: BigDecimal)

/** The lines of one accuracy; null accuracy is a line that came without one. */
data class AccuracySubtotal(val accuracy: String?, val lines: Long, val inputTokens: Long, val outputTokens: Long, val usd: BigDecimal)

/** An invoice as someone asking about one entry needs it: which window, and whether it can still change. */
data class CoveringInvoice(val from: Instant, val to: Instant, val status: ReconcileStatus, val final: Boolean)

/** An invoice as a list of them needs it; the totals are null until it is final. */
data class InvoiceSummary(val invoice: CoveringInvoice, val totalUsd: BigDecimal?, val totalKrw: BigDecimal?)

/** A period's final invoices together; [usd] and [through] are null when there is none. */
data class Charged(val usd: BigDecimal?, val invoices: Long, val notCounted: Long, val through: Instant?)

data class EntryLine(
    val invoice: CoveringInvoice,
    val outcome: String,
    val accuracy: String?,
    val inputTokens: Long,
    val outputTokens: Long,
    val usd: BigDecimal,
)

@Repository
class InvoiceStore(private val jdbc: JdbcClient, private val template: JdbcTemplate) {

    /** Creates the invoice if absent and returns it as it now stands, whoever created it. */
    fun open(key: InvoiceKey, priceVersion: Long): Invoice {
        jdbc.sql(
            """
            INSERT INTO invoices (tenant_id, window_from, window_to, price_version) VALUES (?, ?, ?, ?)
            ON CONFLICT (tenant_id, window_from, window_to) DO NOTHING""",
        ).params(key.tenant, utc(key.from), utc(key.to), priceVersion).update()
        return find(key) ?: error("invoice $key vanished after its insert")
    }

    /**
     * Moves an invoice that holds no token line and is not final to another price version.
     * GPU lines stay as they were rated until [replaceGpuRating] puts the ones of the new version in their place.
     *
     * The invoice row is locked first, in a statement of its own, and the caller's transaction holds that lock.
     * A run that is writing lines at the old version holds the row too ([upsertLinesAt]), so this waits for its chunk
     * and then sees the lines; an update alone would wait and then go on with what it saw before the wait.
     *
     * @return false when the invoice has a token line, has GPU lines that nothing will rate again, is final, or
     *   is not at [from] any more
     */
    fun repin(key: InvoiceKey, from: Long, to: Long, gpuRatedAgain: Boolean = false): Boolean {
        jdbc.sql("SELECT 1 FROM invoices WHERE tenant_id = ? AND window_from = ? AND window_to = ? FOR UPDATE")
            .params(key.tenant, utc(key.from), utc(key.to)).query(Int::class.java).optional()
        // GPU lines do not hold the invoice at its version, because unlike token lines they are rated whole on every
        // attempt; holding it would strand an invoice whose version prices its GPUs and not its first model.
        // The caller passes [gpuRatedAgain] only when a meter will rate them again in the same run.
        // They are kept until that rating succeeds: if the meter could not be read, a later run without one would otherwise
        // find no sign of the GPU time and make the invoice final without it.
        return jdbc.sql(
            """
            UPDATE invoices i SET price_version = ?
            WHERE i.tenant_id = ? AND i.window_from = ? AND i.window_to = ? AND i.price_version = ? AND NOT i.final
              AND NOT EXISTS (SELECT 1 FROM invoice_lines l WHERE l.tenant_id = i.tenant_id
                  AND l.window_from = i.window_from AND l.window_to = i.window_to)
              AND (? OR NOT EXISTS (SELECT 1 FROM invoice_gpu_lines g WHERE g.tenant_id = i.tenant_id
                  AND g.window_from = i.window_from AND g.window_to = i.window_to))""",
        ).params(to, key.tenant, utc(key.from), utc(key.to), from, gpuRatedAgain).update() == 1
    }

    /** The first UTC day [tenant] is billed for, or null when none is stored. */
    fun billingStart(tenant: String): LocalDate? =
        jdbc.sql("SELECT start_day FROM tenant_billing_starts WHERE tenant_id = ?").param(tenant)
            .query { rs, _ -> rs.getObject(1, LocalDate::class.java) }.optional().orElse(null)

    /**
     * Stores [day] as the tenant's start day unless one is stored, and returns the day that now stands.
     * The day of the tenant's earliest invoice is taken when it is earlier, so no invoice is left before the start.
     * The lock is the one a new invoice takes, so an invoice for an earlier window cannot be written beside this insert
     * unseen.
     * It is one transaction because the lock lasts only as long as the transaction that took it.
     */
    @Transactional
    fun ensureBillingStart(tenant: String, day: LocalDate): LocalDate {
        jdbc.sql("SELECT lock_billing_start(?)").param(tenant).query { _, _ -> 0 }.list()
        jdbc.sql(
            """
            INSERT INTO tenant_billing_starts (tenant_id, start_day)
            SELECT ?, LEAST(CAST(? AS date), (SELECT (min(window_from) AT TIME ZONE 'UTC')::date FROM invoices WHERE tenant_id = ?))
            ON CONFLICT (tenant_id) DO NOTHING""",
        ).params(tenant, day, tenant).update()
        return billingStart(tenant) ?: error("the billing start day of $tenant vanished after its insert")
    }

    /** The windows of every invoice of [tenant] that meets [from, until), final or not. */
    fun windowsMeeting(tenant: String, from: Instant, until: Instant): List<Pair<Instant, Instant>> =
        jdbc.sql(
            """
            SELECT window_from, window_to FROM invoices
            WHERE tenant_id = ? AND tstzrange(window_from, window_to) && tstzrange(?, ?) ORDER BY window_from""",
        ).params(tenant, utc(from), utc(until)).query { rs, _ ->
            rs.getObject(1, OffsetDateTime::class.java).toInstant() to rs.getObject(2, OffsetDateTime::class.java).toInstant()
        }.list()

    /**
     * The windows of [tenants] that end at or before [until] and have an invoice that is not final, oldest first.
     * A window counts while it starts at or after [since] or its invoice was made at or after [since].
     * Such an invoice is what a failed rating leaves behind, so these are the windows a later run owes a retry.
     * The second arm is for a day far in the past that a catch-up opened last night: by its window alone it would be
     * outside every later night's reach from the first failure on.
     * Each comes with the price version its token lines were rated at, or null when it holds none and so follows the run.
     * GPU lines do not count: they are rated again on every attempt, at whatever version the invoice then has.
     */
    fun notFinal(tenants: List<String>, since: Instant, until: Instant): List<Pair<InvoiceKey, Long?>> =
        jdbc.sql(
            """
            SELECT i.tenant_id, i.window_from, i.window_to,
                CASE WHEN EXISTS (SELECT 1 FROM invoice_lines l WHERE l.tenant_id = i.tenant_id
                    AND l.window_from = i.window_from AND l.window_to = i.window_to) THEN i.price_version END
            FROM invoices i
            WHERE NOT i.final AND i.tenant_id = ANY (?) AND (i.window_from >= ? OR i.created_at >= ?) AND i.window_to <= ?
            ORDER BY i.window_from, i.tenant_id""",
        ).params(tenants.toTypedArray(), utc(since), utc(since), utc(until)).query { rs, _ ->
            InvoiceKey(
                rs.getString(1),
                rs.getObject(2, OffsetDateTime::class.java).toInstant(),
                rs.getObject(3, OffsetDateTime::class.java).toInstant(),
            ) to (rs.getObject(4) as Long?)
        }.list()

    fun find(key: InvoiceKey): Invoice? =
        jdbc.sql(
            """
            SELECT price_version, status, final, requests, input_tokens, output_tokens, amount_usd_exact, total_usd,
                fx_rate_id, total_krw
            FROM invoices WHERE tenant_id = ? AND window_from = ? AND window_to = ?""",
        ).params(key.tenant, utc(key.from), utc(key.to)).query { rs, _ ->
            val requests = rs.getObject(4) as Long?
            Invoice(
                key = key,
                priceVersion = rs.getLong(1),
                status = ReconcileStatus.valueOf(rs.getString(2)),
                final = rs.getBoolean(3),
                totals = requests?.let { UsageTotals(it, rs.getLong(5), rs.getLong(6)) },
                amountUsdExact = rs.getBigDecimal(7),
                totalUsd = rs.getBigDecimal(8),
                fxRateId = rs.getObject(9) as Long?,
                totalKrw = rs.getBigDecimal(10),
            )
        }.optional().orElse(null)

    /**
     * Writes lines that were rated at [priceVersion], and refuses them when the invoice names another version.
     * The check locks the invoice row until the caller's transaction ends, so [repin] cannot move the version between
     * the check and the insert and leave lines priced at one version under an invoice that names another.
     */
    fun upsertLinesAt(key: InvoiceKey, priceVersion: Long, lines: List<RatedLine>): Int {
        val pinned = jdbc.sql(
            "SELECT price_version FROM invoices WHERE tenant_id = ? AND window_from = ? AND window_to = ? FOR SHARE",
        ).params(key.tenant, utc(key.from), utc(key.to)).query(Long::class.java).optional().orElse(null)
        check(pinned == priceVersion) {
            "invoice $key names price version $pinned and these lines were rated at $priceVersion; another run moved it"
        }
        return upsertLines(key, lines)
    }

    /**
     * Writes lines; a line already present under the same (tenant, window, entry id) is left as it is.
     * That makes a replayed chunk, or a whole rerun, write nothing twice.
     * The one exception is a line stored without an accuracy, from before billing kept it or from a control API that
     * did not send it.
     * Its zero amount was provisional, so a rerun that now has the accuracy replaces it, or the invoice would stay
     * INCOMPLETE however often it was rated.
     * A final invoice holds no such line, because a line without an accuracy keeps its invoice open.
     *
     * @return how many lines were new or replaced a provisional one
     */
    fun upsertLines(key: InvoiceKey, lines: List<RatedLine>): Int {
        if (lines.isEmpty()) {
            return 0
        }
        val counts = template.batchUpdate(
            """
            INSERT INTO invoice_lines (tenant_id, window_from, window_to, entry_id, model, outcome, input_tokens,
                output_tokens, input_usd, output_usd, ended_at, accuracy)
            VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
            ON CONFLICT (tenant_id, window_from, window_to, entry_id) DO UPDATE SET model = EXCLUDED.model,
                outcome = EXCLUDED.outcome, input_tokens = EXCLUDED.input_tokens, output_tokens = EXCLUDED.output_tokens,
                input_usd = EXCLUDED.input_usd, output_usd = EXCLUDED.output_usd, ended_at = EXCLUDED.ended_at,
                accuracy = EXCLUDED.accuracy
            WHERE invoice_lines.accuracy IS NULL AND EXCLUDED.accuracy IS NOT NULL""",
            lines.map {
                arrayOf<Any?>(
                    key.tenant, utc(key.from), utc(key.to), it.entryId, it.model, it.outcome, it.inputTokens, it.outputTokens,
                    it.inputUsd, it.outputUsd, utc(it.endedAt), it.accuracy,
                )
            },
        )
        return counts.sum()
    }

    fun billedTotals(key: InvoiceKey): UsageTotals =
        jdbc.sql(
            """
            SELECT count(*), coalesce(sum(input_tokens), 0), coalesce(sum(output_tokens), 0) FROM invoice_lines
            WHERE tenant_id = ? AND window_from = ? AND window_to = ?""",
        ).params(key.tenant, utc(key.from), utc(key.to))
            .query { rs, _ -> UsageTotals(rs.getLong(1), rs.getLong(2), rs.getLong(3)) }.single()

    /** The exact sum of the lines' amounts; Postgres NUMERIC addition is exact, so no scale is lost here. */
    fun exactAmount(key: InvoiceKey): BigDecimal =
        jdbc.sql(
            """
            SELECT coalesce(sum(input_usd + output_usd), 0) FROM invoice_lines
            WHERE tenant_id = ? AND window_from = ? AND window_to = ?""",
        ).params(key.tenant, utc(key.from), utc(key.to)).query(BigDecimal::class.java).single()

    fun subtotals(key: InvoiceKey): List<ModelSubtotal> =
        jdbc.sql(
            """
            SELECT model, count(*), sum(input_tokens), sum(output_tokens), sum(input_usd + output_usd) FROM invoice_lines
            WHERE tenant_id = ? AND window_from = ? AND window_to = ? GROUP BY model ORDER BY model""",
        ).params(key.tenant, utc(key.from), utc(key.to))
            .query { rs, _ -> ModelSubtotal(rs.getString(1), rs.getLong(2), rs.getLong(3), rs.getLong(4), rs.getBigDecimal(5)) }
            .list()

    /**
     * The lines by accuracy, so a reader of a final invoice sees how much of it is a lower bound and how many requests
     * it did not price.
     */
    fun accuracySubtotals(key: InvoiceKey): List<AccuracySubtotal> =
        jdbc.sql(
            """
            SELECT accuracy, count(*), sum(input_tokens), sum(output_tokens), sum(input_usd + output_usd) FROM invoice_lines
            WHERE tenant_id = ? AND window_from = ? AND window_to = ? GROUP BY accuracy ORDER BY accuracy NULLS FIRST""",
        ).params(key.tenant, utc(key.from), utc(key.to))
            .query { rs, _ -> AccuracySubtotal(rs.getString(1), rs.getLong(2), rs.getLong(3), rs.getLong(4), rs.getBigDecimal(5)) }
            .list()

    /**
     * How many lines carry a zero the ledger does not establish, by [needsEngineCount], counted in the database so a
     * month of lines is never read back to be counted.
     * A NULL accuracy must count, so the free-failure exclusion compares with IS NOT DISTINCT FROM: with `=` the whole
     * NOT would be NULL for it and the line would drop out of the count.
     * RateUsageJobTest checks this predicate against [needsEngineCount] for every outcome and accuracy.
     */
    fun linesNeedingAnEngineCount(key: InvoiceKey): Long =
        jdbc.sql(
            """
            SELECT count(*) FROM invoice_lines
            WHERE tenant_id = ? AND window_from = ? AND window_to = ?
                AND outcome <> 'refused'
                AND (accuracy IS NULL OR accuracy NOT IN ('engine_final', 'engine_partial'))
                AND NOT (accuracy IS NOT DISTINCT FROM 'unknown' AND outcome = 'failed')""",
        ).params(key.tenant, utc(key.from), utc(key.to)).query(Long::class.java).single()

    fun entryIds(key: InvoiceKey): List<String> =
        jdbc.sql("SELECT entry_id FROM invoice_lines WHERE tenant_id = ? AND window_from = ? AND window_to = ? ORDER BY entry_id")
            .params(key.tenant, utc(key.from), utc(key.to)).query(String::class.java).list()

    /** An entry's line and the invoice it is in; an entry has one line at most, because a tenant's windows never overlap. */
    fun lineOf(tenant: String, entryId: String): EntryLine? =
        jdbc.sql(
            """
            SELECT l.window_from, l.window_to, i.status, i.final, l.outcome, l.accuracy, l.input_tokens, l.output_tokens,
                l.input_usd + l.output_usd AS usd
            FROM invoice_lines l JOIN invoices i USING (tenant_id, window_from, window_to)
            WHERE l.tenant_id = ? AND l.entry_id = ?""",
        ).params(tenant, entryId).query { rs, _ ->
            EntryLine(
                CoveringInvoice(
                    rs.getObject("window_from", OffsetDateTime::class.java).toInstant(),
                    rs.getObject("window_to", OffsetDateTime::class.java).toInstant(),
                    ReconcileStatus.valueOf(rs.getString("status")),
                    rs.getBoolean("final"),
                ),
                rs.getString("outcome"),
                rs.getString("accuracy"),
                rs.getLong("input_tokens"),
                rs.getLong("output_tokens"),
                rs.getBigDecimal("usd"),
            )
        }.optional().orElse(null)

    /** The tenant's invoice whose window holds an instant, with or without a line for what ended then. */
    fun covering(tenant: String, at: Instant): CoveringInvoice? =
        jdbc.sql(
            """
            SELECT window_from, window_to, status, final FROM invoices
            WHERE tenant_id = ? AND tstzrange(window_from, window_to) @> CAST(? AS timestamptz)""",
        ).params(tenant, utc(at)).query { rs, _ ->
            CoveringInvoice(
                rs.getObject("window_from", OffsetDateTime::class.java).toInstant(),
                rs.getObject("window_to", OffsetDateTime::class.java).toInstant(),
                ReconcileStatus.valueOf(rs.getString("status")),
                rs.getBoolean("final"),
            )
        }.optional().orElse(null)

    /** The tenant's invoices, newest window first and at most [limit] of them. */
    fun newest(tenant: String, limit: Int): List<InvoiceSummary> =
        jdbc.sql(
            """
            SELECT window_from, window_to, status, final, total_usd, total_krw FROM invoices
            WHERE tenant_id = ? ORDER BY window_from DESC, window_to DESC LIMIT ?""",
        ).params(tenant, limit).query { rs, _ ->
            InvoiceSummary(
                CoveringInvoice(
                    rs.getObject("window_from", OffsetDateTime::class.java).toInstant(),
                    rs.getObject("window_to", OffsetDateTime::class.java).toInstant(),
                    ReconcileStatus.valueOf(rs.getString("status")),
                    rs.getBoolean("final"),
                ),
                rs.getBigDecimal("total_usd"),
                rs.getBigDecimal("total_krw"),
            )
        }.list()

    /**
     * What the tenant was charged from [from] until [to].
     * The rounded totals are summed, because they are what the invoices say; the exact amounts would round to another sum.
     * An invoice that is not final, or that reaches out of the period, has no amount of this period and is only counted.
     */
    fun charged(tenant: String, from: Instant, to: Instant): Charged =
        jdbc.sql(
            """
            SELECT sum(total_usd) FILTER (WHERE whole) AS usd, count(*) FILTER (WHERE whole) AS counted,
                count(*) FILTER (WHERE NOT whole) AS not_counted, max(window_to) FILTER (WHERE whole) AS through
            FROM (
                SELECT total_usd, window_to, final AND window_from >= p.a AND window_to <= p.b AS whole
                FROM invoices, (SELECT CAST(? AS timestamptz) AS a, CAST(? AS timestamptz) AS b) p
                WHERE tenant_id = ? AND window_from < p.b AND window_to > p.a) i""",
        ).params(utc(from), utc(to), tenant).query { rs, _ ->
            Charged(
                rs.getBigDecimal("usd"),
                rs.getLong("counted"),
                rs.getLong("not_counted"),
                rs.getObject("through", OffsetDateTime::class.java)?.toInstant(),
            )
        }.single()

    /** @param reason which decisions a SETTLED attempt relied on; null for any other outcome */
    fun recordReconciliation(key: InvoiceKey, outcome: ReconcileStatus, billed: UsageTotals, metered: UsageTotals, reason: String? = null) {
        jdbc.sql(
            """
            INSERT INTO invoice_reconciliations (tenant_id, window_from, window_to, outcome, reason, billed_requests,
                billed_input_tokens, billed_output_tokens, metered_requests, metered_input_tokens, metered_output_tokens)
            VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)""",
        ).params(
            key.tenant, utc(key.from), utc(key.to), outcome.name, reason, billed.requests, billed.inputTokens, billed.outputTokens,
            metered.requests, metered.inputTokens, metered.outputTokens,
        ).update()
    }

    /**
     * Records an attempt that did not compare, because the ledger could not be shown to hold the whole window.
     * Both sides' totals are kept beside the reason, so a later reader sees what the comparison would have found.
     */
    fun recordIncomplete(key: InvoiceKey, billed: UsageTotals, metered: UsageTotals, reason: String) {
        jdbc.sql(
            """
            INSERT INTO invoice_reconciliations (tenant_id, window_from, window_to, outcome, reason, billed_requests,
                billed_input_tokens, billed_output_tokens, metered_requests, metered_input_tokens, metered_output_tokens)
            VALUES (?, ?, ?, 'INCOMPLETE', ?, ?, ?, ?, ?, ?, ?)""",
        ).params(
            key.tenant, utc(key.from), utc(key.to), reason, billed.requests, billed.inputTokens, billed.outputTokens,
            metered.requests, metered.inputTokens, metered.outputTokens,
        ).update()
    }

    /**
     * Locks the invoice for the rest of the caller's transaction and refuses it unless it still is what was reconciled:
     * at [priceVersion], with lines that add up to [billed].
     * Another run may have moved the version or written lines since the comparison, and the invoice would then store the
     * totals of one state beside the lines of the other.
     * A line writer takes the same row ([upsertLinesAt]), so no line can be added between this check and the commit.
     */
    fun lockReconciled(key: InvoiceKey, priceVersion: Long, billed: UsageTotals) {
        val pinned = jdbc.sql(
            "SELECT price_version FROM invoices WHERE tenant_id = ? AND window_from = ? AND window_to = ? FOR UPDATE",
        ).params(key.tenant, utc(key.from), utc(key.to)).query(Long::class.java).optional().orElse(null)
        check(pinned == priceVersion) { "invoice $key names price version $pinned and was reconciled at $priceVersion; another run moved it" }
        val now = billedTotals(key)
        check(now == billed) { "invoice $key was reconciled at $billed and its lines now add up to $now; another run wrote lines" }
    }

    fun setStatus(key: InvoiceKey, status: ReconcileStatus) {
        jdbc.sql("UPDATE invoices SET status = ? WHERE tenant_id = ? AND window_from = ? AND window_to = ?")
            .params(status.name, key.tenant, utc(key.from), utc(key.to)).update()
    }

    /** The decisions the invoice relies on, each with the amount it adds beside the rated lines. */
    fun settlements(key: InvoiceKey): List<Settlement> =
        jdbc.sql(
            """
            SELECT settlement_id, source, gap_key, uncounted_requests, adjustment_usd, reason, settled_at FROM invoice_settlements
            WHERE tenant_id = ? AND window_from = ? AND window_to = ? ORDER BY settlement_id""",
        ).params(key.tenant, utc(key.from), utc(key.to)).query { rs, _ ->
            Settlement(
                id = rs.getLong(1),
                gap = rs.getString(2)?.let { GapRef(it, rs.getString(3)) },
                uncountedRequests = rs.getObject(4) as Long?,
                adjustmentUsd = rs.getBigDecimal(5),
                reason = rs.getString(6),
                settledAt = rs.getObject(7, OffsetDateTime::class.java).toInstant(),
            )
        }.list()

    /**
     * Pins every figure and makes the invoice final: SETTLED when it relies on [settlements], RECONCILED otherwise.
     * The settlements are written in the caller's transaction, so none is ever stored on an invoice that did not become
     * final with it.
     */
    fun finalize(
        key: InvoiceKey,
        totals: UsageTotals,
        exact: BigDecimal,
        payable: BigDecimal,
        fxRateId: Long,
        krw: BigDecimal,
        settlements: List<Settlement> = emptyList(),
        gpu: GpuRated? = null,
    ) {
        for (s in settlements) {
            jdbc.sql(
                """
                INSERT INTO invoice_settlements (tenant_id, window_from, window_to, settlement_id, source, gap_key,
                    uncounted_requests, adjustment_usd, reason, settled_at)
                VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)""",
            ).params(
                key.tenant, utc(key.from), utc(key.to), s.id, s.gap?.source, s.gap?.key, s.uncountedRequests, s.adjustmentUsd,
                s.reason, utc(s.settledAt),
            ).update()
        }
        val status = if (settlements.isEmpty()) ReconcileStatus.RECONCILED else ReconcileStatus.SETTLED
        val n = jdbc.sql(
            """
            UPDATE invoices SET status = ?, final = true, requests = ?, input_tokens = ?, output_tokens = ?,
                amount_usd_exact = ?, total_usd = ?, fx_rate_id = ?, total_krw = ?, gpu_nanos = ?, gpu_usd_exact = ?,
                finalized_at = now()
            WHERE tenant_id = ? AND window_from = ? AND window_to = ? AND NOT final""",
        ).params(
            status.name, totals.requests, totals.inputTokens, totals.outputTokens, exact, payable, fxRateId, krw,
            gpu?.gpuNanos, gpu?.usdExact,
            key.tenant, utc(key.from), utc(key.to),
        ).update()
        check(n == 1) { "invoice $key was not open to finalize" }
    }

    /**
     * Replaces the invoice's GPU rating and its lines with [rated], which was rated at [priceVersion].
     * They are replaced whole, not merged: the lines are a function of the meter's rows, and a pod whose row changed
     * since an earlier attempt must not keep that attempt's line beside the new ones.
     * The invoice row is locked first, so [repin] and [finalize] wait for this, and lines priced at one version are
     * never left under an invoice that names another.
     */
    fun replaceGpuRating(key: InvoiceKey, priceVersion: Long, rated: GpuRating.Rated) {
        val pinned = jdbc.sql(
            "SELECT price_version FROM invoices WHERE tenant_id = ? AND window_from = ? AND window_to = ? FOR UPDATE",
        ).params(key.tenant, utc(key.from), utc(key.to)).query(Long::class.java).optional().orElse(null)
        check(pinned == priceVersion) {
            "invoice $key names price version $pinned and its GPU time was rated at $priceVersion; another run moved it"
        }
        for (table in listOf("invoice_gpu_lines", "invoice_gpu_ratings")) {
            jdbc.sql("DELETE FROM $table WHERE tenant_id = ? AND window_from = ? AND window_to = ?")
                .params(key.tenant, utc(key.from), utc(key.to)).update()
        }
        jdbc.sql(
            """
            INSERT INTO invoice_gpu_ratings (tenant_id, window_from, window_to, price_version, gpu_class, covered_from_unix_nanos,
                covered_through_unix_nanos, lines, gpu_nanos, usd_exact)
            VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)""",
        ).params(
            key.tenant, utc(key.from), utc(key.to), priceVersion, rated.gpuClass, GpuRater.unixNanos(rated.covered.from),
            GpuRater.unixNanos(rated.covered.through), rated.lines.size.toLong(), rated.gpuNanos, rated.usdExact,
        ).update()
        if (rated.lines.isEmpty()) {
            return
        }
        template.batchUpdate(
            """
            INSERT INTO invoice_gpu_lines (tenant_id, window_from, window_to, pod_uid, namespace, pod_name, gpu_class, gpus,
                held_from_unix_nanos, held_to_unix_nanos, gpu_nanos, evidence, ledger_state, start_incomplete,
                policy_changed, usd_per_gpu_second, usd)
            VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)""",
            rated.lines.map {
                arrayOf<Any?>(
                    key.tenant, utc(key.from), utc(key.to), it.podUid, it.namespace, it.podName, it.gpuClass, it.gpus,
                    GpuRater.unixNanos(it.heldFrom), GpuRater.unixNanos(it.heldTo), it.gpuNanos, it.evidence, it.ledgerState,
                    it.startIncomplete, it.policyChanged, it.usdPerGpuSecond, it.usd,
                )
            },
        )
    }

    /** The invoice's GPU rating, or null when GPU time was not rated for it. */
    fun gpuRating(key: InvoiceKey): GpuRated? =
        jdbc.sql(
            """
            SELECT gpu_class, lines, gpu_nanos, usd_exact, price_version FROM invoice_gpu_ratings
            WHERE tenant_id = ? AND window_from = ? AND window_to = ?""",
        ).params(key.tenant, utc(key.from), utc(key.to))
            .query { rs, _ -> GpuRated(rs.getString(1), rs.getLong(2), rs.getLong(3), rs.getBigDecimal(4), rs.getLong(5)) }
            .optional().orElse(null)

    /** The GPU lines by evidence, so a reader sees how much rests on a kubelet finish and how much on a list. */
    fun gpuEvidenceSubtotals(key: InvoiceKey): List<GpuEvidenceSubtotal> =
        jdbc.sql(
            """
            SELECT evidence, count(*), sum(gpu_nanos), sum(usd) FROM invoice_gpu_lines
            WHERE tenant_id = ? AND window_from = ? AND window_to = ? GROUP BY evidence ORDER BY evidence""",
        ).params(key.tenant, utc(key.from), utc(key.to))
            .query { rs, _ -> GpuEvidenceSubtotal(rs.getString(1), rs.getLong(2), rs.getBigDecimal(3).toBigIntegerExact(), rs.getBigDecimal(4)) }
            .list()

    private fun utc(i: Instant): OffsetDateTime = i.atOffset(ZoneOffset.UTC)
}

/**
 * An invoice's GPU rating as stored: how many lines, their GPU-nanoseconds, their exact amount and the price version
 * they were rated at, which is not the invoice's own while the invoice waits to be rated again.
 */
data class GpuRated(val gpuClass: String, val lines: Long, val gpuNanos: Long, val usdExact: BigDecimal, val priceVersion: Long)

data class GpuEvidenceSubtotal(val evidence: String, val lines: Long, val gpuNanos: java.math.BigInteger, val usd: BigDecimal)

@Repository
class JdbcGpuPriceSource(private val jdbc: JdbcClient) : GpuPriceSource {
    override fun prices(version: Long): Map<String, BigDecimal> =
        jdbc.sql("SELECT gpu_class, usd_per_gpu_second FROM gpu_prices WHERE version = ?").param(version)
            .query { rs, _ -> rs.getString(1) to rs.getBigDecimal(2) }.list().toMap()
}
