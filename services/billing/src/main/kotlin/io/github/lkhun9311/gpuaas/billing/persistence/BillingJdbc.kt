package io.github.lkhun9311.gpuaas.billing.persistence

import io.github.lkhun9311.gpuaas.billing.fx.FxRate
import io.github.lkhun9311.gpuaas.billing.fx.FxRates
import io.github.lkhun9311.gpuaas.billing.rating.InvoiceKey
import io.github.lkhun9311.gpuaas.billing.rating.RatedLine
import io.github.lkhun9311.gpuaas.billing.rating.ReconcileStatus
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
     * Moves an invoice that holds no line and is not final to another price version.
     * Nothing was rated at the old version then, so no figure changes its price.
     *
     * @return false when the invoice has a line, is final, or is not at [from] any more
     */
    fun repin(key: InvoiceKey, from: Long, to: Long): Boolean =
        jdbc.sql(
            """
            UPDATE invoices i SET price_version = ?
            WHERE i.tenant_id = ? AND i.window_from = ? AND i.window_to = ? AND i.price_version = ? AND NOT i.final
              AND NOT EXISTS (SELECT 1 FROM invoice_lines l WHERE l.tenant_id = i.tenant_id
                  AND l.window_from = i.window_from AND l.window_to = i.window_to)""",
        ).params(to, key.tenant, utc(key.from), utc(key.to), from).update() == 1

    /**
     * The windows of [tenants] that start at or after [since], end at or before [until] and have an invoice that is
     * not final, oldest first.
     * Such an invoice is what a failed rating leaves behind, so these are the windows a later run owes a retry.
     */
    fun notFinal(tenants: List<String>, since: Instant, until: Instant): List<InvoiceKey> =
        jdbc.sql(
            """
            SELECT tenant_id, window_from, window_to FROM invoices
            WHERE NOT final AND tenant_id = ANY (?) AND window_from >= ? AND window_to <= ?
            ORDER BY window_from, tenant_id""",
        ).params(tenants.toTypedArray(), utc(since), utc(until)).query { rs, _ ->
            InvoiceKey(
                rs.getString(1),
                rs.getObject(2, OffsetDateTime::class.java).toInstant(),
                rs.getObject(3, OffsetDateTime::class.java).toInstant(),
            )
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
     * Writes lines; a line already present under the same (tenant, window, entry id) is left as it is.
     * That makes a replayed chunk, or a whole rerun, write nothing twice.
     *
     * @return how many lines were new
     */
    fun upsertLines(key: InvoiceKey, lines: List<RatedLine>): Int {
        if (lines.isEmpty()) {
            return 0
        }
        val counts = template.batchUpdate(
            """
            INSERT INTO invoice_lines (tenant_id, window_from, window_to, entry_id, model, outcome, input_tokens,
                output_tokens, input_usd, output_usd, ended_at)
            VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
            ON CONFLICT (tenant_id, window_from, window_to, entry_id) DO NOTHING""",
            lines.map {
                arrayOf<Any>(
                    key.tenant, utc(key.from), utc(key.to), it.entryId, it.model, it.outcome, it.inputTokens, it.outputTokens,
                    it.inputUsd, it.outputUsd, utc(it.endedAt),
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

    fun entryIds(key: InvoiceKey): List<String> =
        jdbc.sql("SELECT entry_id FROM invoice_lines WHERE tenant_id = ? AND window_from = ? AND window_to = ? ORDER BY entry_id")
            .params(key.tenant, utc(key.from), utc(key.to)).query(String::class.java).list()

    fun recordReconciliation(key: InvoiceKey, outcome: ReconcileStatus, billed: UsageTotals, metered: UsageTotals) {
        jdbc.sql(
            """
            INSERT INTO invoice_reconciliations (tenant_id, window_from, window_to, outcome, billed_requests,
                billed_input_tokens, billed_output_tokens, metered_requests, metered_input_tokens, metered_output_tokens)
            VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)""",
        ).params(
            key.tenant, utc(key.from), utc(key.to), outcome.name, billed.requests, billed.inputTokens, billed.outputTokens,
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

    fun setStatus(key: InvoiceKey, status: ReconcileStatus) {
        jdbc.sql("UPDATE invoices SET status = ? WHERE tenant_id = ? AND window_from = ? AND window_to = ?")
            .params(status.name, key.tenant, utc(key.from), utc(key.to)).update()
    }

    fun finalize(key: InvoiceKey, totals: UsageTotals, exact: BigDecimal, payable: BigDecimal, fxRateId: Long, krw: BigDecimal) {
        val n = jdbc.sql(
            """
            UPDATE invoices SET status = 'RECONCILED', final = true, requests = ?, input_tokens = ?, output_tokens = ?,
                amount_usd_exact = ?, total_usd = ?, fx_rate_id = ?, total_krw = ?, finalized_at = now()
            WHERE tenant_id = ? AND window_from = ? AND window_to = ? AND NOT final""",
        ).params(
            totals.requests, totals.inputTokens, totals.outputTokens, exact, payable, fxRateId, krw,
            key.tenant, utc(key.from), utc(key.to),
        ).update()
        check(n == 1) { "invoice $key was not open to finalize" }
    }

    private fun utc(i: Instant): OffsetDateTime = i.atOffset(ZoneOffset.UTC)
}
