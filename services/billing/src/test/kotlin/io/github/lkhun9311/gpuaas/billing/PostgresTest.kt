package io.github.lkhun9311.gpuaas.billing

import io.github.lkhun9311.gpuaas.billing.batch.FakeControlApi
import io.github.lkhun9311.gpuaas.billing.batch.FakeControlApiConfig
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.UsageRecord
import java.time.Instant
import java.time.LocalDate
import java.time.ZoneOffset
import org.springframework.beans.factory.annotation.Autowired
import org.springframework.boot.test.context.SpringBootTest
import org.springframework.boot.testcontainers.service.connection.ServiceConnection
import org.springframework.context.annotation.Import
import org.springframework.jdbc.core.simple.JdbcClient
import org.springframework.test.context.ActiveProfiles
import org.testcontainers.containers.PostgreSQLContainer

/**
 * One real Postgres for every test class, and the in-process control API in place of the real one.
 * It is a real Postgres because the guarantees under test live there: ON CONFLICT, the exclusion constraint, the
 * finality triggers and NUMERIC arithmetic.
 */
@SpringBootTest
@ActiveProfiles("test")
@Import(FakeControlApiConfig::class, io.github.lkhun9311.gpuaas.billing.batch.FakeGpuMeterConfig::class)
abstract class PostgresTest {

    @Autowired
    lateinit var jdbc: JdbcClient

    @Autowired
    lateinit var fake: FakeControlApi

    companion object {
        @ServiceConnection
        @JvmStatic
        val POSTGRES: PostgreSQLContainer<*> = PostgreSQLContainer("postgres:16-alpine").withCreateContainerCmdModifier { cmd ->
            // On a shared host the database may be confined to some CPUs.
            System.getenv("TESTCONTAINERS_CPUSET")?.takeIf { it.isNotBlank() }?.let { cmd.hostConfig?.withCpusetCpus(it) }
        }

        init {
            POSTGRES.start()
        }

        const val QWEN = "qwen2.5-3b-instruct"
        const val LLAMA = "llama-3.1-8b-instruct"

        /** Version 1's prices in micro-USD per million tokens, so a test can total them in exact integer arithmetic. */
        val PRICE_MICROS = mapOf(QWEN to (150_000L to 600_000L), LLAMA to (50_000L to 80_000L))

        /** The UTC day [2026-11-day, +1d), one per test, so tests never share an invoice or an exchange rate. */
        fun day(d: Int): Pair<Instant, Instant> {
            val from = LocalDate.of(2026, 11, d).atStartOfDay().toInstant(ZoneOffset.UTC)
            return from to from.plusSeconds(86_400)
        }

        /**
         * [n] rows inside the window, alternating the two models, with rows [clusterFrom, clusterTo) all ending in the
         * same second, so a chunk boundary can fall among rows that share an end time.
         */
        fun rows(from: Instant, n: Int, clusterFrom: Int = 95, clusterTo: Int = 110): List<UsageRecord> = (0 until n).map { i ->
            val second = if (i in clusterFrom until clusterTo) clusterFrom.toLong() else i.toLong()
            val ended = from.plusSeconds(60 + second * 7)
            UsageRecord.newBuilder()
                .setEntryId("e-%05d".format(i))
                .setSource("gateway")
                .setRequestId("r-$i")
                .setModel(if (i % 2 == 0) QWEN else LLAMA)
                .setStatus(200)
                .setOutcome("completed")
                .setAccuracy("engine_final")
                .setInputTokens(1_000L + i * 37)
                .setOutputTokens(100L + i * 11)
                .setStartedAt(FakeControlApi.ts(ended.minusMillis(800)))
                .setEndedAt(FakeControlApi.ts(ended))
                .build()
        }

        /** The exact amount of [rows] at version 1, in integer micro-USD-per-million arithmetic, at scale 12. */
        fun expectedUsd(rows: List<UsageRecord>): java.math.BigDecimal {
            var micros = 0L
            for (r in rows) {
                val (inP, outP) = PRICE_MICROS.getValue(r.model)
                micros += r.inputTokens * inP + r.outputTokens * outP
            }
            return java.math.BigDecimal.valueOf(micros, 12)
        }
    }

    /** Price version 1, created once; a version already used by an invoice cannot gain rows, so it is never re-seeded. */
    fun seedPrices() {
        if (jdbc.sql("SELECT count(*) FROM token_price_versions WHERE version = 1").query(Long::class.java).single() > 0) {
            return
        }
        jdbc.sql("INSERT INTO token_price_versions (version, description) VALUES (1, 'test prices')").update()
        for ((model, p) in PRICE_MICROS) {
            jdbc.sql("INSERT INTO token_prices VALUES (1, ?, ?, ?)")
                .params(model, java.math.BigDecimal.valueOf(p.first, 6), java.math.BigDecimal.valueOf(p.second, 6)).update()
        }
    }

    fun seedRate(date: LocalDate, version: Int, krwPerUsd: String) {
        jdbc.sql(
            "INSERT INTO fx_rates (base, quote, rate_date, version, krw_per_usd, source, source_date) VALUES ('USD', 'KRW', ?, ?, ?, ?, ?)",
        ).params(date, version, java.math.BigDecimal(krwPerUsd), "test-source", date).update()
    }
}
