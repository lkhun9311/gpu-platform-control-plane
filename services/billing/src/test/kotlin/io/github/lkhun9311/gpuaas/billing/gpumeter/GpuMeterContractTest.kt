package io.github.lkhun9311.gpuaas.billing.gpumeter

import com.sun.net.httpserver.HttpServer
import io.github.lkhun9311.gpuaas.billing.config.BillingProperties
import io.github.lkhun9311.gpuaas.billing.rating.GpuRater
import io.github.lkhun9311.gpuaas.billing.rating.GpuRating
import io.github.lkhun9311.gpuaas.billing.rating.InvoiceKey
import io.github.lkhun9311.gpuaas.billing.rating.MeterSpan
import java.math.BigDecimal
import java.net.InetSocketAddress
import java.nio.file.Files
import java.nio.file.Path
import java.time.Duration
import java.time.Instant
import java.util.concurrent.atomic.AtomicReference
import org.assertj.core.api.Assertions.assertThat
import org.assertj.core.api.Assertions.assertThatThrownBy
import org.junit.jupiter.api.AfterEach
import org.junit.jupiter.api.BeforeEach
import org.junit.jupiter.api.Test
import org.junit.jupiter.api.io.TempDir

/**
 * The operator's GPU meter export as billing reads it.
 *
 * The page is internal/gpumeter/testdata/export-page.json, which the Go test TestExportWireFormatMatchesGolden compares
 * with the bytes the export handler writes.
 * So a field the Go side renames fails that test until the file follows, and the file then fails this one.
 *
 * Mutation that turns the first test red: leave `lastSeenRunning` out of the mapping in `GpuMeterJson.parse`.
 * Mutation that turns the third red: drop the check of the echoed tenant and window in `HttpGpuMeterSource.read`.
 * Mutation that turns the fourth red: accept any status in `HttpGpuMeterSource.read`.
 */
class GpuMeterContractTest {
    private val golden: String = Files.readString(Path.of("../../internal/gpumeter/testdata/export-page.json"))
    private val from = Instant.parse("2026-12-01T00:00:00Z")
    private val to = Instant.parse("2026-12-02T00:00:00Z")
    private val key = InvoiceKey("team-a", from, to)

    private lateinit var server: HttpServer
    private val body = AtomicReference(golden)
    private val status = AtomicReference(200)
    private val seenQuery = AtomicReference<String>()

    @TempDir
    lateinit var dir: Path

    @BeforeEach
    fun serve() {
        server = HttpServer.create(InetSocketAddress("127.0.0.1", 0), 0)
        server.createContext(HttpGpuMeterSource.PATH) { ex ->
            seenQuery.set(ex.requestURI.rawQuery)
            val ok = ex.requestHeaders.getFirst("Authorization") == "Bearer s3cret"
            val bytes = (if (ok) body.get() else "unauthorized").toByteArray()
            ex.sendResponseHeaders(if (ok) status.get() else 401, bytes.size.toLong())
            ex.responseBody.use { it.write(bytes) }
        }
        server.start()
    }

    @AfterEach
    fun stop() {
        server.stop(0)
    }

    private fun source(token: String = "s3cret\n"): HttpGpuMeterSource {
        val file = dir.resolve("token")
        Files.writeString(file, token)
        return HttpGpuMeterSource(
            BillingProperties.GpuMeter("http://127.0.0.1:${server.address.port}", file.toString(), Duration.ofSeconds(5)),
        )
    }

    @Test
    fun `the page the operator writes is read field by field`() {
        val page = GpuMeterJson.parse(golden)

        assertThat(page.resource).isEqualTo("nvidia.com/gpu")
        assertThat(page.tenant).isEqualTo("team-a")
        assertThat(page.from).isEqualTo(from)
        assertThat(page.to).isEqualTo(to)
        assertThat(page.coverage).containsExactly(MeterSpan(Instant.parse("2026-12-01T02:01:40Z"), Instant.parse("2026-12-01T02:01:55Z")))
        assertThat(page.intervals.map { it.uid }).containsExactly("u-gone", "u-noend", "u-observed", "u-open")
        val observed = page.intervals.single { it.uid == "u-observed" }
        // Nanoseconds survive the wire, so billing computes the GPU-nanoseconds the ledger holds.
        assertThat(observed.startedAt).isEqualTo(Instant.parse("2026-12-01T01:00:00.123456789Z"))
        assertThat(observed.endedAt).isEqualTo(Instant.parse("2026-12-01T02:00:00Z"))
        assertThat(observed.gpus).isEqualTo(2)
        assertThat(observed.lastSeenRunning).isNull()
        val gone = page.intervals.single { it.uid == "u-gone" }
        assertThat(gone.state).isEqualTo("unobserved_end")
        assertThat(gone.startIncomplete).isTrue()
        assertThat(gone.lastSeenRunning).isEqualTo(Instant.parse("2026-12-01T02:01:40Z"))
        assertThat(gone.endedAt).isNull()
        assertThat(page.intervals.single { it.uid == "u-open" }.policyChanged).isTrue()
        val lost = page.unplaced.single()
        assertThat(lost.uid).isEqualTo("u-lost")
        assertThat(lost.reason).isEqualTo("start_lost")
        assertThat(lost.createdAt).isEqualTo(Instant.parse("2026-12-01T00:00:50Z"))
        assertThat(lost.firstSeenAt).isEqualTo(Instant.parse("2026-12-01T02:01:40Z"))
    }

    @Test
    fun `the golden page is refused as a day, for every reason it carries`() {
        val rating = GpuRater.rate(key, GpuMeterJson.parse(golden), mapOf("nvidia.com/gpu" to BigDecimal("0.000277778")))

        val reasons = (rating as GpuRating.Refused).reasons
        assertThat(reasons).anyMatch { it == "the GPU meter has no record of [2026-12-01T00:00:00Z, 2026-12-01T02:01:40Z)" }
        assertThat(reasons).anyMatch { it == "the GPU meter has no record of [2026-12-01T02:01:55Z, 2026-12-02T00:00:00Z)" }
        assertThat(reasons).anyMatch { it.contains("pod ns-a/lost (u-lost)") }
        assertThat(reasons).anyMatch { it.contains("pod ns-a/open (u-open) is still open") }
        assertThat(reasons).anyMatch { it.contains("pod ns-a/noend (u-noend) ended at a time nothing recorded") }
    }

    @Test
    fun `the source asks for its tenant and window with the token, and refuses an answer to another question`() {
        val page = source().read(key)

        assertThat(page.intervals).hasSize(4)
        assertThat(seenQuery.get()).isEqualTo("tenant=team-a&from=2026-12-01T00%3A00%3A00Z&to=2026-12-02T00%3A00%3A00Z")
        // The same page, asked for another tenant and for another day.
        assertThatThrownBy { source().read(InvoiceKey("team-b", from, to)) }.hasMessageContaining("was asked for")
        assertThatThrownBy { source().read(InvoiceKey("team-a", to, to.plusSeconds(86_400))) }.hasMessageContaining("was asked for")
    }

    @Test
    fun `an answer that is not a whole page is an error, never an empty window`() {
        assertThatThrownBy { source(token = "wrong\n").read(key) }.hasMessageContaining("answered 401")
        status.set(422)
        assertThatThrownBy { source().read(key) }.hasMessageContaining("answered 422")
        status.set(200)
        // A page without its coverage is not a page with none.
        body.set(golden.replace("\"coverage\"", "\"covered\""))
        assertThatThrownBy { source().read(key) }.isInstanceOf(Exception::class.java)
        body.set(golden.replace("\"gpus\": 2,", ""))
        assertThatThrownBy { source().read(key) }.isInstanceOf(Exception::class.java)
        assertThatThrownBy { source(token = "\n").read(key) }.hasMessageContaining("is empty")
        assertThatThrownBy { BillingProperties.GpuMeter(url = "http://meter:8090") }.hasMessageContaining("no token-file")
    }
}
