package io.github.lkhun9311.gpuaas.controlapi.release.gateway

import com.fasterxml.jackson.core.JsonParser
import com.fasterxml.jackson.databind.DeserializationFeature
import com.fasterxml.jackson.databind.JsonNode
import com.fasterxml.jackson.databind.ObjectMapper
import io.github.lkhun9311.gpuaas.controlapi.release.TenantApiKey
import io.github.lkhun9311.gpuaas.controlapi.release.port.ServedModels
import io.github.lkhun9311.gpuaas.controlapi.release.port.ServedModels.Answer
import io.github.lkhun9311.gpuaas.controlapi.release.port.ServedModels.NotAnsweredException
import io.github.lkhun9311.gpuaas.controlapi.release.port.ServedModels.Replica
import java.io.IOException
import java.net.URI
import java.net.http.HttpClient
import java.net.http.HttpRequest
import java.net.http.HttpResponse
import java.time.Duration
import org.slf4j.LoggerFactory

/**
 * Reads the gateway's served-revision route (internal/gateway/servedrevision.go) with the key a caller sent.
 *
 * @param url the gateway's tenant-facing base URL, or empty when there is none
 */
class GatewayServedModels(private val url: String) : ServedModels {

    private val log = LoggerFactory.getLogger(GatewayServedModels::class.java)

    // A redirect is never followed, because it would carry a tenant's key to whatever it names.
    private val http = HttpClient.newBuilder().connectTimeout(TIMEOUT).followRedirects(HttpClient.Redirect.NEVER).build()

    // A second value after the first, or a key given twice, would be dropped without a word.
    private val json = ObjectMapper().enable(DeserializationFeature.FAIL_ON_TRAILING_TOKENS)
        .enable(JsonParser.Feature.STRICT_DUPLICATE_DETECTION)

    override fun configured(): Boolean = url.isNotBlank()

    override fun ask(tenantApiKey: TenantApiKey, deployment: String): Answer {
        // The name has passed the CRD's own rule by now, so it needs no escaping.
        val request = HttpRequest.newBuilder(URI.create("${url.trimEnd('/')}/v1/gpuaas/deployments/$deployment/served-revision"))
            .timeout(TIMEOUT)
            .header("Authorization", "Bearer ${tenantApiKey.reveal()}")
            .GET()
            .build()
        val response = try {
            http.send(request, HttpResponse.BodyHandlers.ofInputStream())
        } catch (e: IOException) {
            // The cause can name an address, so it goes to the log and not to the caller.
            log.warn("the gateway did not answer a served revision check: {}", e.toString())
            throw NotAnsweredException("the gateway did not answer")
        } catch (e: InterruptedException) {
            Thread.currentThread().interrupt()
            throw IllegalStateException("interrupted while the gateway was asked", e)
        }
        return try {
            // Closing the body unread drops the connection, so a refusal is not read at all.
            response.body().use { body ->
                if (response.statusCode() != 200) {
                    throw NotAnsweredException(refusal(response.statusCode()))
                }
                val bytes = body.readNBytes(MAX_ANSWER_BYTES + 1)
                if (bytes.size > MAX_ANSWER_BYTES) {
                    throw NotAnsweredException("the gateway's answer is too long to be one")
                }
                read(json.readTree(bytes))
            }
        } catch (e: IOException) {
            // The call's deadline interrupts this thread, and ClusterCalls has to see that and not a broken answer.
            if (e.cause is InterruptedException) {
                throw IllegalStateException("interrupted while the gateway answered", e)
            }
            log.warn("the gateway's served revision answer could not be read: {}", e.toString())
            throw NotAnsweredException("the gateway's answer could not be read")
        }
    }

    private fun refusal(status: Int): String = "the gateway answered $status: " + when (status) {
        401 -> "it does not know the tenant_api_key"
        403 -> "the key's tenant has no policy"
        404 -> "it routes the key's tenant to no deployment of this name, or is older than this check"
        429 -> "the tenant is over its rate limit, or has another check running"
        else -> "it could not check what is served"
    }

    /**
     * Every field the gateway always sends must be there, and none may be there that this does not know.
     * A gateway of another version can say something this would otherwise drop, such as that a replica is draining.
     */
    private fun read(n: JsonNode): Answer {
        fields(n, setOf("namespace", "name", "uid", "generation", "model", "uncovered", "refusal", "replicas"), emptySet())
        val model = n.text("model")
        return Answer(
            n.text("namespace"),
            n.text("name"),
            n.text("uid"),
            n.typed("generation") { it.isIntegralNumber && it.canConvertToLong() }.longValue(),
            model,
            n.typed("uncovered", JsonNode::isArray).map {
                typed(it.isTextual && it.textValue().isNotEmpty())
                it.textValue()
            },
            n.text("refusal"),
            n.typed("replicas", JsonNode::isArray).map {
                fields(it, setOf("pod", "podUID", "draining", "answered"), setOf("reason", "model", "artifact", "revision"))
                val answered = it.flag("answered")
                if (answered && it.text("model") != model) {
                    throw NotAnsweredException("the gateway's answer names two models")
                }
                Replica(
                    it.text("pod"),
                    it.text("podUID"),
                    it.flag("draining"),
                    answered,
                    it.text("reason"),
                    it.text("artifact"),
                    it.text("revision"),
                )
            },
        )
    }

    private fun fields(n: JsonNode, always: Set<String>, sometimes: Set<String>) {
        val names = n.fieldNames().asSequence().toSet()
        if (!n.isObject || !names.containsAll(always) || !(always + sometimes).containsAll(names)) {
            throw NotAnsweredException("the gateway is of another version than this check")
        }
    }

    // Jackson turns a value of another type into an empty one, which would read as an engine that said nothing.
    private fun typed(asExpected: Boolean) {
        if (!asExpected) {
            throw NotAnsweredException("the gateway's answer has a value of the wrong type")
        }
    }

    private fun JsonNode.typed(name: String, expected: (JsonNode) -> Boolean): JsonNode = this[name].also { typed(expected(it)) }

    private fun JsonNode.flag(name: String): Boolean = typed(name, JsonNode::isBoolean).booleanValue()

    /** Empty when the field is absent, which the gateway leaves out only when it is empty. */
    private fun JsonNode.text(name: String): String = if (has(name)) typed(name, JsonNode::isTextual).textValue() else ""

    private companion object {
        /** Past the gateway's own 8 s budget and below the 10 s a call here may take by default. */
        val TIMEOUT: Duration = Duration.ofSeconds(9)

        /** Above what 64 replicas can fill with fields of 512 bytes, every one of them escaped. */
        const val MAX_ANSWER_BYTES = 1 shl 20
    }
}
