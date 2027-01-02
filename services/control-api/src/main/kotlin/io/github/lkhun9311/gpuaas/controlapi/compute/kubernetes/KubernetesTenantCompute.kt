package io.github.lkhun9311.gpuaas.controlapi.compute.kubernetes

import io.fabric8.kubernetes.api.model.GenericKubernetesResource
import io.fabric8.kubernetes.api.model.HasMetadata
import io.fabric8.kubernetes.api.model.ListOptionsBuilder
import io.fabric8.kubernetes.api.model.Quantity
import io.fabric8.kubernetes.client.KubernetesClient
import io.fabric8.kubernetes.client.KubernetesClientException
import io.fabric8.kubernetes.client.RequestConfigBuilder
import io.fabric8.kubernetes.client.dsl.base.ResourceDefinitionContext
import io.github.lkhun9311.gpuaas.controlapi.compute.ComputeUnreadableException
import io.github.lkhun9311.gpuaas.controlapi.compute.port.TenantCompute
import io.github.lkhun9311.gpuaas.controlapi.compute.port.TenantCompute.Job
import io.github.lkhun9311.gpuaas.controlapi.compute.port.TenantCompute.Page
import io.github.lkhun9311.gpuaas.controlapi.compute.port.TenantCompute.Queue
import io.github.lkhun9311.gpuaas.controlapi.compute.port.TenantCompute.Quota
import io.github.lkhun9311.gpuaas.controlapi.release.kubernetes.GPU_QUOTA_POLICIES
import io.github.lkhun9311.gpuaas.controlapi.release.kubernetes.KubernetesTenantNamespaces
import io.github.lkhun9311.gpuaas.controlapi.release.kubernetes.PLATFORM_GROUP
import io.github.lkhun9311.gpuaas.controlapi.release.kubernetes.kube
import io.github.lkhun9311.gpuaas.controlapi.release.port.TenantNamespaces
import java.time.OffsetDateTime
import java.time.format.DateTimeParseException
import java.util.Optional
import org.springframework.stereotype.Component

/**
 * How long one read may take; a setting, not a measurement.
 * The quota takes six reads.
 * The console's server gives up after 15 s, and could then not say that it is the cluster that does not answer.
 */
private const val READ_TIMEOUT_MILLIS = 2_000

/** How many objects one answer holds; a setting, not a measurement. */
const val MAX_ITEMS = 200L

val ML_TRAINING_JOBS: ResourceDefinitionContext = ResourceDefinitionContext.Builder()
    .withGroup(PLATFORM_GROUP).withVersion("v1").withKind("MLTrainingJob").withPlural("mltrainingjobs")
    .withNamespaced(true).build()

/** The version internal/controller writes them in. */
val LOCAL_QUEUES: ResourceDefinitionContext = ResourceDefinitionContext.Builder()
    .withGroup("kueue.x-k8s.io").withVersion("v1beta1").withKind("LocalQueue").withPlural("localqueues")
    .withNamespaced(true).build()

private const val GPU = "nvidia.com/gpu"

private typealias Fields = Map<*, *>

/** A tenant's training jobs, queues and quota as its people's screens read them. */
@Component
class KubernetesTenantCompute(client: KubernetesClient) : TenantCompute {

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

    override fun jobs(namespace: String): Page<Job> = page(ML_TRAINING_JOBS, namespace, ::job)

    override fun queues(namespace: String): Page<Queue> = page(LOCAL_QUEUES, namespace, ::queue)

    override fun quota(tenant: String, namespace: String): Optional<Quota> {
        val found = readable { kube { reader.genericKubernetesResources(GPU_QUOTA_POLICIES).list().items } }
        // The same choice as KubernetesTenantNamespaces makes, so this is the policy that named the namespace.
        val policy = found.filter { it.fields("spec")["tenant"] == tenant }
            .minWithOrNull(compareBy<GenericKubernetesResource>({ it.metadata.creationTimestamp ?: "" }, { it.metadata.name }))
            ?.takeIf { it.fields("spec")["targetNamespace"] == namespace }
            ?: return Optional.empty()
        val spec = policy.fields("spec")
        val fromQueue = spec["trainingQuota"] == true
        val rate = spec.fields("rateLimit")
        return Optional.of(
            Quota(
                policy.fields("status").text("phase"),
                spec.fields("limits").int("gpuCount") ?: 0,
                if (fromQueue) usedInQueue(policy, tenant, namespace) else usedInNamespace(policy, namespace),
                fromQueue,
                rate.int("requestsPerMinute"),
                rate.int("burst"),
                // The gateway reads zero as no cap, as the policy's own documentation says.
                spec.int("maxOutputTokens")?.takeIf { it > 0 },
                spec.int("maxOpenRequests")?.takeIf { it > 0 },
            ),
        )
    }

    // An object of the expected name that somebody else made counts something else, so only the policy's own is read.
    private fun usedInQueue(policy: GenericKubernetesResource, tenant: String, namespace: String): Long? =
        page(LOCAL_QUEUES, namespace) { it }.items
            .firstOrNull { it.metadata.name == "gpu-$tenant" && it.belongsTo(policy) }
            ?.let { queue(it).gpusUsed }

    private fun usedInNamespace(policy: GenericKubernetesResource, namespace: String): Long? =
        readable { kube { reader.resourceQuotas().inNamespace(namespace).withName("gpuquota-${policy.metadata.name}").get() } }
            ?.takeIf { it.belongsTo(policy) }
            ?.status?.used?.get("requests.$GPU")?.let(::whole)

    private fun HasMetadata.belongsTo(policy: GenericKubernetesResource): Boolean = metadata.ownerReferences.any {
        it.controller == true && it.kind == "GPUQuotaPolicy" && it.name == policy.metadata.name && it.uid == policy.metadata.uid
    }

    private fun <T> page(kind: ResourceDefinitionContext, namespace: String, map: (GenericKubernetesResource) -> T): Page<T> {
        val list = readable {
            kube {
                reader.genericKubernetesResources(kind).inNamespace(namespace)
                    .list(ListOptionsBuilder().withLimit(MAX_ITEMS).build())
            }
        }
        return Page(list.items.map(map), !list.metadata?.`continue`.isNullOrEmpty())
    }

    /** Whatever [kube] does not call an outage is the apiserver's refusal of this service, whose text no tenant may see. */
    private fun <T> readable(read: () -> T): T = try {
        read()
    } catch (e: KubernetesClientException) {
        throw ComputeUnreadableException(e)
    }

    private fun job(o: GenericKubernetesResource): Job {
        val spec = o.fields("spec")
        val status = o.fields("status")
        val group = spec["distributed"] as? Fields
        val synced = status.condition("JobSynced")
        return Job(
            o.metadata.name,
            spec.text("queue"),
            status.text("phase"),
            synced?.takeIf { it["status"] == "False" }?.text("reason").orEmpty(),
            o.metadata.deletionTimestamp != null,
            group?.int("worldSize") ?: maxOf(spec.int("parallelism") ?: 1, 1),
            spec.int("gpuCount") ?: 0,
            group?.let { status.int("readyRanks") },
            (status["attempts"] as? List<*>)?.size ?: 0,
            group?.int("maxRestarts") ?: 0,
            time(o.metadata.creationTimestamp),
            time(status["admittedAt"]),
            time(status["runningObservedAt"]),
            status.text("admitToRunningSeconds").ifEmpty { null },
            time(status["lastTransitionTime"]),
        )
    }

    private fun queue(o: GenericKubernetesResource): Queue {
        val status = o.fields("status")
        val active = status.condition("Active")?.let { it["status"] == "True" }
        val gpus = (status["flavorUsage"] as? List<*>).orEmpty().filterIsInstance<Fields>()
            .flatMap { (it["resources"] as? List<*>).orEmpty().filterIsInstance<Fields>() }
            .filter { it["name"] == GPU }
        return Queue(
            o.metadata.name,
            active,
            gpus.takeIf { it.isNotEmpty() }?.sumOf { whole(Quantity.parse(it["total"].toString())) },
            // Kueue leaves its counts out of a status it has not written, and they would read as zero.
            active?.let { status.int("pendingWorkloads") ?: 0 },
            active?.let { status.int("admittedWorkloads") ?: 0 },
        )
    }

    private fun whole(q: Quantity): Long = Quantity.getAmountInBytes(q).toLong()

    private fun time(text: Any?): OffsetDateTime? = try {
        (text as? String)?.let(OffsetDateTime::parse)
    } catch (e: DateTimeParseException) {
        null
    }

    private fun GenericKubernetesResource.fields(key: String): Fields = additionalProperties[key] as? Fields ?: emptyMap<String, Any?>()
    private fun Fields.fields(key: String): Fields = this[key] as? Fields ?: emptyMap<String, Any?>()
    private fun Fields.text(key: String): String = (this[key] as? String).orEmpty()
    private fun Fields.int(key: String): Int? = (this[key] as? Number)?.toInt()
    private fun Fields.condition(type: String): Fields? =
        (this["conditions"] as? List<*>).orEmpty().filterIsInstance<Fields>().firstOrNull { it["type"] == type }
}
