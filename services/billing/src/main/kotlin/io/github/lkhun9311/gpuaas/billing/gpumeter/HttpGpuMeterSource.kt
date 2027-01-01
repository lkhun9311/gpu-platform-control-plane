package io.github.lkhun9311.gpuaas.billing.gpumeter

import com.fasterxml.jackson.databind.DeserializationFeature
import com.fasterxml.jackson.databind.ObjectMapper
import com.fasterxml.jackson.module.kotlin.jacksonObjectMapper
import com.fasterxml.jackson.module.kotlin.readValue
import io.github.lkhun9311.gpuaas.billing.config.BillingProperties
import io.github.lkhun9311.gpuaas.billing.rating.GpuMeterPage
import io.github.lkhun9311.gpuaas.billing.rating.GpuMeterSource
import io.github.lkhun9311.gpuaas.billing.rating.InvoiceKey
import io.github.lkhun9311.gpuaas.billing.rating.MeterInterval
import io.github.lkhun9311.gpuaas.billing.rating.MeterSpan
import io.github.lkhun9311.gpuaas.billing.rating.UnplacedPod
import java.net.HttpURLConnection
import java.net.URI
import java.net.URLEncoder
import java.net.http.HttpClient
import java.net.http.HttpRequest
import java.net.http.HttpResponse
import java.nio.charset.StandardCharsets
import java.nio.file.Files
import java.nio.file.Path
import java.time.Instant
import org.springframework.context.annotation.Bean
import org.springframework.context.annotation.Configuration

/**
 * The GPU meter's export as the operator sends it (internal/gpumeter/export.go).
 * The golden page internal/gpumeter/testdata/export-page.json is written by the Go side and parsed here by
 * GpuMeterContractTest, so a field renamed on either side fails a test.
 * A field the meter adds later is ignored, and a field this reader needs and does not get is an error.
 */
object GpuMeterJson {
    private data class Span(val from: String, val through: String)

    private data class Interval(
        val uid: String,
        val namespace: String,
        val name: String,
        val gpus: Long,
        val state: String,
        val startedAt: String,
        val endedAt: String? = null,
        val lastSeenRunning: String? = null,
        val startIncomplete: Boolean,
        val policyChanged: Boolean,
    )

    private data class Unplaced(
        val uid: String,
        val namespace: String,
        val name: String,
        val gpus: Long,
        val reason: String,
        val createdAt: String,
        val firstSeenAt: String,
    )

    private data class Page(
        val resource: String,
        val tenant: String,
        val from: String,
        val to: String,
        val coverage: List<Span>,
        val intervals: List<Interval>,
        val unplaced: List<Unplaced>,
    )

    private val mapper: ObjectMapper = jacksonObjectMapper()
        .configure(DeserializationFeature.FAIL_ON_UNKNOWN_PROPERTIES, false)
        // A missing number would otherwise become 0 and a missing flag false, which are answers nobody gave.
        .configure(DeserializationFeature.FAIL_ON_NULL_FOR_PRIMITIVES, true)

    fun parse(json: String): GpuMeterPage {
        val p: Page = mapper.readValue(json)
        return GpuMeterPage(
            resource = p.resource,
            tenant = p.tenant,
            from = Instant.parse(p.from),
            to = Instant.parse(p.to),
            coverage = p.coverage.map { MeterSpan(Instant.parse(it.from), Instant.parse(it.through)) },
            intervals = p.intervals.map {
                MeterInterval(
                    it.uid, it.namespace, it.name, it.gpus, it.state, Instant.parse(it.startedAt), it.endedAt?.let(Instant::parse),
                    it.lastSeenRunning?.let(Instant::parse), it.startIncomplete, it.policyChanged,
                )
            },
            unplaced = p.unplaced.map {
                UnplacedPod(it.uid, it.namespace, it.name, it.gpus, it.reason, Instant.parse(it.createdAt), Instant.parse(it.firstSeenAt))
            },
        )
    }
}

/**
 * Reads the GPU meter's export over HTTP with a bearer token.
 *
 * Anything but a 200 whose page answers the tenant and window asked for is an error, and the job then fails before a
 * GPU line is written: an unreachable meter is not a window with no GPU time.
 * The token is read again for every call, so a replaced Secret is picked up without a restart.
 */
class HttpGpuMeterSource(private val props: BillingProperties.GpuMeter) : GpuMeterSource {
    private val http: HttpClient = HttpClient.newBuilder().connectTimeout(props.deadline).build()

    override val configured: Boolean = true

    override fun read(key: InvoiceKey): GpuMeterPage {
        val query = listOf("tenant" to key.tenant, "from" to key.from.toString(), "to" to key.to.toString())
            .joinToString("&") { (k, v) -> "$k=${URLEncoder.encode(v, StandardCharsets.UTF_8)}" }
        val token = Files.readString(Path.of(props.tokenFile)).trimEnd('\r', '\n')
        check(token.isNotEmpty()) { "the GPU meter token file ${props.tokenFile} is empty" }
        val request = HttpRequest.newBuilder(URI.create("${props.url.trimEnd('/')}$PATH?$query"))
            .timeout(props.deadline)
            .header("Authorization", "Bearer $token")
            .GET()
            .build()
        val response = http.send(request, HttpResponse.BodyHandlers.ofString(StandardCharsets.UTF_8))
        check(response.statusCode() == HttpURLConnection.HTTP_OK) {
            "the GPU meter answered ${response.statusCode()} for $key: ${response.body().take(MAX_ERROR_CHARS)}"
        }
        val page = GpuMeterJson.parse(response.body())
        check(page.tenant == key.tenant && page.from == key.from && page.to == key.to) {
            "the GPU meter answered for ${page.tenant} [${page.from}, ${page.to}) and was asked for $key"
        }
        return page
    }

    companion object {
        const val PATH = "/gpu-meter/intervals"
        private const val MAX_ERROR_CHARS = 300
    }
}

/** What stands in for the meter when none is configured. */
object NoGpuMeter : GpuMeterSource {
    override val configured: Boolean = false

    override fun read(key: InvoiceKey): GpuMeterPage = error("no GPU meter is configured, so nothing may read one")
}

@Configuration
class GpuMeterConfig {
    @Bean
    fun gpuMeterSource(props: BillingProperties): GpuMeterSource =
        if (props.gpuMeter.url.isBlank()) NoGpuMeter else HttpGpuMeterSource(props.gpuMeter)
}
