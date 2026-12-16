package io.github.lkhun9311.gpuaas.controlapi.release.kubernetes

import com.fasterxml.jackson.databind.ObjectMapper
import io.fabric8.kubernetes.api.model.GenericKubernetesResource
import io.fabric8.kubernetes.client.KubernetesClient
import io.fabric8.kubernetes.client.KubernetesClientException
import io.fabric8.kubernetes.client.dsl.base.ResourceDefinitionContext
import io.github.lkhun9311.gpuaas.controlapi.error.InvalidRequestException
import io.github.lkhun9311.gpuaas.controlapi.error.NotFoundException
import io.github.lkhun9311.gpuaas.controlapi.release.AvailableCondition
import io.github.lkhun9311.gpuaas.controlapi.release.ClusterUnavailableException
import io.github.lkhun9311.gpuaas.controlapi.release.ConcurrentReleaseException
import io.github.lkhun9311.gpuaas.controlapi.release.DeploymentState
import io.github.lkhun9311.gpuaas.controlapi.release.ModelRelease
import io.github.lkhun9311.gpuaas.controlapi.release.RolloutStatus
import io.github.lkhun9311.gpuaas.controlapi.release.port.InferenceDeployments
import io.github.lkhun9311.gpuaas.controlapi.release.port.TenantNamespaces
import java.util.Optional
import org.springframework.stereotype.Component

/** The API group of api/v1 (groupversion_info.go). */
const val PLATFORM_GROUP = "platform.lkhun9311.github.io"

/** The release this API last wrote into the spec, as JSON. */
const val RELEASE_ANNOTATION = "$PLATFORM_GROUP/release"

/** The rollback target this API keeps, as JSON; absent when there is none. */
const val PREVIOUS_RELEASE_ANNOTATION = "$PLATFORM_GROUP/previous-release"

val INFERENCE_DEPLOYMENTS: ResourceDefinitionContext = ResourceDefinitionContext.Builder()
    .withGroup(PLATFORM_GROUP).withVersion("v1").withKind("InferenceDeployment").withPlural("inferencedeployments")
    .withNamespaced(true).build()

val GPU_QUOTA_POLICIES: ResourceDefinitionContext = ResourceDefinitionContext.Builder()
    .withGroup(PLATFORM_GROUP).withVersion("v1").withKind("GPUQuotaPolicy").withPlural("gpuquotapolicies")
    .withNamespaced(false).build()

/**
 * InferenceDeployments read and written as untyped objects.
 * The Go types are the schema's only definition, so no Java model is generated beside them to drift; the fields read
 * here are the few a release touches and the status the controller writes.
 */
@Component
class KubernetesInferenceDeployments(private val client: KubernetesClient) : InferenceDeployments {

    private val json = ObjectMapper()

    override fun find(namespace: String, name: String): Optional<DeploymentState> =
        Optional.ofNullable(kube { resource(namespace, name).get() }?.let { toState(it) })

    override fun write(read: DeploymentState, current: ModelRelease, previous: ModelRelease?): DeploymentState {
        val obj = kube { resource(read.namespace, read.name).get() }
            ?: throw NotFoundException("InferenceDeployment ${read.namespace}/${read.name} not found")
        // The write carries the version that was read, not the one just fetched, so a change in between is refused by
        // the apiserver rather than overwritten.
        obj.metadata.resourceVersion = read.version
        val spec = obj.map("spec")
        spec.map("model")["storageUri"] = current.storageUri
        spec["image"] = current.image
        if (current.modelRevision.isNotEmpty()) {
            spec.map("engine").map("vllm")["modelRevision"] = current.modelRevision
        }
        val annotations = obj.metadata.annotations ?: HashMap<String, String>().also { obj.metadata.annotations = it }
        annotations[RELEASE_ANNOTATION] = encode(current)
        if (previous == null) {
            annotations.remove(PREVIOUS_RELEASE_ANNOTATION)
        } else {
            annotations[PREVIOUS_RELEASE_ANNOTATION] = encode(previous)
        }
        val written = try {
            kube { client.genericKubernetesResources(INFERENCE_DEPLOYMENTS).inNamespace(read.namespace).resource(obj).update() }
        } catch (e: KubernetesClientException) {
            throw when (e.code) {
                409 -> ConcurrentReleaseException("the InferenceDeployment changed while the release was written; read it again")
                404 -> NotFoundException("InferenceDeployment ${read.namespace}/${read.name} not found")
                // The CRD's own validation, such as the pattern on modelRevision, refused the spec the caller asked for.
                400, 422 -> InvalidRequestException(e.status?.message ?: "the apiserver refused the release")
                else -> e
            }
        }
        return toState(written)
    }

    private fun resource(namespace: String, name: String) =
        client.genericKubernetesResources(INFERENCE_DEPLOYMENTS).inNamespace(namespace).withName(name)

    private fun toState(o: GenericKubernetesResource): DeploymentState {
        val spec: Map<*, *> = o.mapOrNull("spec") ?: emptyMap<String, Any?>()
        val engine = (spec["engine"] as? Map<*, *>)
        val revision = ((engine?.get("vllm") as? Map<*, *>)?.get("modelRevision") as? String).orEmpty()
        val specRelease = ModelRelease(
            "",
            ((spec["model"] as? Map<*, *>)?.get("storageUri") as? String).orEmpty(),
            (spec["image"] as? String).orEmpty(),
            revision,
        )
        val annotations = o.metadata.annotations.orEmpty()
        val status: Map<*, *> = o.mapOrNull("status") ?: emptyMap<String, Any?>()
        val available = (status["conditions"] as? List<*>).orEmpty().filterIsInstance<Map<*, *>>()
            .firstOrNull { it["type"] == "Available" }
            ?.let {
                AvailableCondition(
                    it["status"] as? String ?: "",
                    it["reason"] as? String ?: "",
                    it["message"] as? String ?: "",
                    (it["observedGeneration"] as? Number)?.toLong() ?: 0,
                )
            }
        return DeploymentState(
            o.metadata.namespace,
            o.metadata.name,
            o.metadata.resourceVersion,
            specRelease,
            decode(annotations[RELEASE_ANNOTATION]),
            decode(annotations[PREVIOUS_RELEASE_ANNOTATION]),
            engine != null,
            RolloutStatus(
                o.metadata.generation ?: 0,
                (status["observedGeneration"] as? Number)?.toLong() ?: 0,
                status["phase"] as? String ?: "",
                (status["readyReplicas"] as? Number)?.toInt() ?: 0,
                available,
            ),
        )
    }

    private fun encode(r: ModelRelease): String = json.writeValueAsString(
        mapOf("id" to r.id, "storageUri" to r.storageUri, "image" to r.image, "modelRevision" to r.modelRevision),
    )

    /**
     * A record edited by hand into something unreadable is treated as absent.
     * Absent costs a name in the answer or refuses a rollback; guessing would roll back to a release nobody kept.
     */
    private fun decode(value: String?): ModelRelease? {
        if (value.isNullOrBlank()) {
            return null
        }
        return try {
            val m = json.readValue(value, Map::class.java)
            val storageUri = m["storageUri"] as? String
            if (storageUri.isNullOrEmpty()) {
                null
            } else {
                ModelRelease(m["id"] as? String, storageUri, m["image"] as? String, m["modelRevision"] as? String)
            }
        } catch (e: Exception) {
            null
        }
    }
}

/**
 * A tenant's namespace by the gateway's rule (internal/gateway/ratelimit.go, policyForTenant): the oldest
 * GPUQuotaPolicy naming the tenant, ties broken by the lower name, and its targetNamespace.
 * Using the gateway's rule means a tenant can release only into the namespace its own requests are routed to.
 */
@Component
class KubernetesTenantNamespaces(private val client: KubernetesClient) : TenantNamespaces {

    override fun namespaceOf(tenant: String): Optional<String> {
        val policies = kube { client.genericKubernetesResources(GPU_QUOTA_POLICIES).list().items }
        val oldest = policies
            .filter { (it.mapOrNull("spec")?.get("tenant") as? String) == tenant }
            // RFC 3339 times in UTC with a fixed format, as the apiserver writes them, sort as strings.
            .minWithOrNull(compareBy<GenericKubernetesResource>({ it.metadata.creationTimestamp ?: "" }, { it.metadata.name }))
        val ns = oldest?.mapOrNull("spec")?.get("targetNamespace") as? String
        // An empty namespace would match no request, but it is refused here too rather than relied on.
        return Optional.ofNullable(ns?.takeIf { it.isNotEmpty() })
    }
}

/**
 * Runs a Kubernetes call and turns an apiserver that cannot answer into a refusal a caller may retry.
 * A 403 from the apiserver is left alone: it means this service's own RBAC is wrong, which is a fault, not an outage.
 */
private fun <T> kube(block: () -> T): T = try {
    block()
} catch (e: KubernetesClientException) {
    if (e.code == 0 || e.code >= 500) {
        throw ClusterUnavailableException("the Kubernetes API is unavailable", e)
    }
    throw e
}

@Suppress("UNCHECKED_CAST")
private fun GenericKubernetesResource.map(key: String): MutableMap<String, Any?> =
    additionalProperties[key] as? MutableMap<String, Any?> ?: error("InferenceDeployment has no $key")

@Suppress("UNCHECKED_CAST")
private fun MutableMap<String, Any?>.map(key: String): MutableMap<String, Any?> =
    this[key] as? MutableMap<String, Any?> ?: error("InferenceDeployment spec has no $key")

private fun GenericKubernetesResource.mapOrNull(key: String): Map<*, *>? = additionalProperties[key] as? Map<*, *>
