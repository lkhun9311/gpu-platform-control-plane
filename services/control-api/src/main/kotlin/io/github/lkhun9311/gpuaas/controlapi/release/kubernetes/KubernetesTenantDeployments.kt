package io.github.lkhun9311.gpuaas.controlapi.release.kubernetes

import io.fabric8.kubernetes.api.model.GenericKubernetesResource
import io.fabric8.kubernetes.client.KubernetesClient
import io.fabric8.kubernetes.client.KubernetesClientException
import io.fabric8.kubernetes.client.RequestConfigBuilder
import io.github.lkhun9311.gpuaas.controlapi.release.AvailableCondition
import io.github.lkhun9311.gpuaas.controlapi.release.DeploymentsUnreadableException
import io.github.lkhun9311.gpuaas.controlapi.release.ObservedDeployment
import io.github.lkhun9311.gpuaas.controlapi.release.port.TenantDeployments
import io.github.lkhun9311.gpuaas.controlapi.release.port.TenantNamespaces
import java.time.OffsetDateTime
import java.time.format.DateTimeParseException
import org.springframework.stereotype.Component

/**
 * How long one read may take; a setting, not a measurement.
 * An answer takes five reads.
 * The console's server gives up after 15 s, and could then not say that it is the cluster that does not answer.
 */
private const val READ_TIMEOUT_MILLIS = 2_500

/** A tenant's InferenceDeployments as its people's screens read them. */
@Component
class KubernetesTenantDeployments(client: KubernetesClient) : TenantDeployments {

    // It shares the connections of the client it is made from, so it is not closed here.
    // The shared client repeats a failed read for longer than anybody waits at a screen, and the screen asks again itself.
    private val reader: KubernetesClient = client.newClient(
        RequestConfigBuilder(client.configuration.requestConfig).withRequestRetryBackoffLimit(0)
            .withRequestTimeout(READ_TIMEOUT_MILLIS).build(),
    ).adapt(KubernetesClient::class.java)

    private val policies = KubernetesTenantNamespaces(reader)

    private val bounded = object : TenantNamespaces {
        override fun read() = readable { policies.read() }
        override fun namespace(namespace: String) = readable { policies.namespace(namespace) }
    }

    override fun namespaces(): TenantNamespaces = bounded

    override fun `in`(namespace: String): List<ObservedDeployment> = readable {
        kube { reader.genericKubernetesResources(INFERENCE_DEPLOYMENTS).inNamespace(namespace).list().items }
    }.map(::observed)

    /** Whatever [kube] does not call an outage is the apiserver's refusal of this service, whose text no tenant may see. */
    private fun <T> readable(read: () -> T): T = try {
        read()
    } catch (e: KubernetesClientException) {
        throw DeploymentsUnreadableException(e)
    }

    private fun observed(o: GenericKubernetesResource): ObservedDeployment {
        val spec = o.additionalProperties["spec"] as? Map<*, *> ?: emptyMap<String, Any?>()
        val status = o.additionalProperties["status"] as? Map<*, *> ?: emptyMap<String, Any?>()
        val conditions = (status["conditions"] as? List<*>).orEmpty().filterIsInstance<Map<*, *>>().associateBy { it["type"] }
        val available = conditions["Available"]
        // Under an autoscaler or an external owner spec.replicas is only where the count started.
        val scaledElsewhere = spec["autoscaling"] != null || spec["replicasOwner"] == "External"
        return ObservedDeployment(
            o.metadata.name,
            ((spec["model"] as? Map<*, *>)?.get("name") as? String).orEmpty(),
            o.metadata.generation ?: 0,
            (status["observedGeneration"] as? Number)?.toLong() ?: 0,
            (status["readyReplicas"] as? Number)?.toInt() ?: 0,
            if (scaledElsewhere) null else (spec["replicas"] as? Number)?.toInt() ?: 0,
            o.metadata.deletionTimestamp != null,
            available?.let {
                AvailableCondition(
                    it["status"] as? String ?: "",
                    it["reason"] as? String ?: "",
                    // The message is the cluster's own text, so it stops here.
                    "",
                    (it["observedGeneration"] as? Number)?.toLong() ?: 0,
                )
            },
            (conditions["CapacityBlocked"]?.takeIf { it["status"] == "True" }?.get("reason") as? String).orEmpty(),
            (available?.get("lastTransitionTime") as? String)?.let(::time),
        )
    }

    private fun time(text: String): OffsetDateTime? = try {
        OffsetDateTime.parse(text)
    } catch (e: DateTimeParseException) {
        null
    }
}
