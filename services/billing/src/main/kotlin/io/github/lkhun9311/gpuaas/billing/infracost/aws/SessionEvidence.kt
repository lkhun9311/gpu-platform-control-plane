package io.github.lkhun9311.gpuaas.billing.infracost.aws

import com.fasterxml.jackson.databind.JsonNode
import com.fasterxml.jackson.databind.ObjectMapper
import io.github.lkhun9311.gpuaas.billing.infracost.ActualCost
import io.github.lkhun9311.gpuaas.billing.infracost.ActualCostLine
import io.github.lkhun9311.gpuaas.billing.infracost.ActualCostSource
import io.github.lkhun9311.gpuaas.billing.infracost.InstanceInterval
import io.github.lkhun9311.gpuaas.billing.infracost.Lifecycle
import io.github.lkhun9311.gpuaas.billing.infracost.PriceStep
import java.math.BigDecimal
import java.nio.file.Files
import java.nio.file.Path
import java.time.OffsetDateTime

/**
 * Reads what a paid session wrote into its evidence directory: instances.tsv and spot-price-history.json.
 * Both are written by hack/eks-gitops-session.sh; neither carries an account or instance id.
 * Nothing here calls AWS: the price history is the session's own copy of `aws ec2 describe-spot-price-history`.
 */
object SessionEvidence {
    const val INSTANCES = "instances.tsv"
    const val SPOT_HISTORY = "spot-price-history.json"
    private val HEADER = listOf("label", "instance_type", "availability_zone", "lifecycle", "launch_time", "end_time", "end_source")
    private const val LINUX = "Linux/UNIX"
    private const val OPEN = "open"
    private val CLOSED_SOURCES = setOf("transition-reason", "observed-after")

    fun intervals(dir: Path): List<InstanceInterval> = parseInstances(Files.readString(dir.resolve(INSTANCES)))

    fun spotSteps(dir: Path, mapper: ObjectMapper = ObjectMapper()): List<PriceStep> =
        parseSpotHistory(mapper.readTree(dir.resolve(SPOT_HISTORY).toFile()))

    fun parseInstances(tsv: String): List<InstanceInterval> {
        val lines = tsv.lines().filter { it.isNotBlank() }
        require(lines.isNotEmpty() && lines[0].split('\t') == HEADER) { "$INSTANCES must start with the header ${HEADER.joinToString("\\t")}" }
        return lines.drop(1).mapIndexed { i, line ->
            val f = line.split('\t')
            require(f.size == HEADER.size) { "$INSTANCES row ${i + 1} has ${f.size} fields, not ${HEADER.size}" }
            if (f[6] == OPEN || f[5].isEmpty()) {
                throw OpenIntervalException(
                    "$INSTANCES row ${i + 1} (${f[0]}) is open: the session did not see it terminated, so any end " +
                        "rated here would understate its cost",
                )
            }
            require(f[6] in CLOSED_SOURCES) { "$INSTANCES row ${i + 1}: unknown end_source '${f[6]}'" }
            InstanceInterval(
                label = f[0],
                instanceType = f[1],
                availabilityZone = f[2],
                lifecycle = when (f[3]) {
                    "spot" -> Lifecycle.SPOT
                    "on-demand" -> Lifecycle.ON_DEMAND
                    else -> throw IllegalArgumentException("$INSTANCES row ${i + 1}: unknown lifecycle '${f[3]}'")
                },
                start = OffsetDateTime.parse(f[4]).toInstant(),
                end = OffsetDateTime.parse(f[5]).toInstant(),
            )
        }
    }

    /** The output of describe-spot-price-history --output json, Linux rows only, since the sessions run Linux nodes. */
    fun parseSpotHistory(root: JsonNode): List<PriceStep> {
        val rows = root.get("SpotPriceHistory") ?: throw IllegalArgumentException("no SpotPriceHistory array")
        require(rows.isArray) { "SpotPriceHistory is not an array" }
        return rows.filter { it.text("ProductDescription") == LINUX }.map {
            PriceStep(
                instanceType = it.text("InstanceType"),
                availabilityZone = it.text("AvailabilityZone"),
                at = OffsetDateTime.parse(it.text("Timestamp")).toInstant(),
                // The CLI prints the price as a string, so it is read as a decimal and never passes through a double.
                usdPerHour = BigDecimal(it.text("SpotPrice")),
            )
        }
    }

    private fun JsonNode.text(field: String): String =
        get(field)?.takeIf { it.isTextual }?.asText() ?: throw IllegalArgumentException("a row has no text field $field")
}

/** An instance the session could not confirm terminated; its cost is unknown, not the cost up to some time. */
class OpenIntervalException(message: String) : RuntimeException(message)

/**
 * The stub [ActualCostSource]: one JSON file per session, written by hand or by a later Cost Explorer export.
 * The file is `{"session": ..., "source": ..., "lines": [{"service": ..., "usd": "1.23"}]}`, amounts as strings.
 */
class JsonFileActualCostSource(private val dir: Path, private val mapper: ObjectMapper = ObjectMapper()) : ActualCostSource {
    override fun actual(session: String): ActualCost? {
        require(session.matches(Regex("[A-Za-z0-9._-]+"))) { "not a session name: $session" }
        val f = dir.resolve("$session.json")
        if (!Files.exists(f)) {
            return null
        }
        val root = mapper.readTree(f.toFile())
        require(root.path("session").asText() == session) { "$f is for session ${root.path("session").asText()}, not $session" }
        val lines = root.path("lines").map {
            val usd = it.get("usd")
            // A JSON number would have been parsed as a double on some writer's side; only a string is exact end to end.
            require(usd != null && usd.isTextual) { "$f: every usd must be a decimal string" }
            ActualCostLine(it.path("service").asText(), BigDecimal(usd.asText()))
        }
        return ActualCost(session, root.path("source").asText(), lines)
    }
}
