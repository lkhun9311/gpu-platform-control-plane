package io.github.lkhun9311.gpuaas.controlapi.maintenance.kubernetes

import io.fabric8.kubernetes.api.model.Quantity
import io.fabric8.kubernetes.api.model.Taint
import io.fabric8.kubernetes.client.KubernetesClient
import io.fabric8.kubernetes.client.KubernetesClientException
import io.fabric8.kubernetes.client.RequestConfigBuilder
import io.fabric8.kubernetes.client.dsl.base.PatchContext
import io.fabric8.kubernetes.client.dsl.base.PatchType
import io.github.lkhun9311.gpuaas.controlapi.maintenance.NodesUnreadableException
import io.github.lkhun9311.gpuaas.controlapi.maintenance.port.Nodes
import io.github.lkhun9311.gpuaas.controlapi.maintenance.port.Nodes.Eviction
import io.github.lkhun9311.gpuaas.controlapi.maintenance.port.Nodes.Node
import io.github.lkhun9311.gpuaas.controlapi.maintenance.port.Nodes.Pod
import io.github.lkhun9311.gpuaas.controlapi.release.ClusterUnavailableException
import io.github.lkhun9311.gpuaas.controlapi.release.kubernetes.kube
import java.util.Optional
import java.util.UUID
import org.slf4j.LoggerFactory
import org.springframework.stereotype.Component

/** How long one call may take; a setting, not a measurement. */
private const val CALL_TIMEOUT_MILLIS = 5_000

private const val GPU = "nvidia.com/gpu"
private const val NO_SCHEDULE = "NoSchedule"
private const val MIRROR = "kubernetes.io/config.mirror"

private const val CONFLICT = 409
private const val NOT_FOUND = 404
private const val TOO_MANY_REQUESTS = 429
private const val INTERNAL_ERROR = 500
private const val FIRST_CALLER_ERROR = 400

/** The taints internal/controller sets on a node that is not ready or that reported a GPU fault. */
private val FAULT_TAINTS = setOf("platform.lkhun9311.github.io/unhealthy", "platform.lkhun9311.github.io/gpu-fault")

/** Nodes and the Pods on them through the Kubernetes API. */
@Component
class KubernetesNodes(client: KubernetesClient) : Nodes {

    private val log = LoggerFactory.getLogger(KubernetesNodes::class.java)

    // It shares the connections of the client it is made from, so it is not closed here.
    // The next pass tries again itself, and a call repeated in here would hold up every other maintenance.
    private val api: KubernetesClient = client.newClient(
        RequestConfigBuilder(client.configuration.requestConfig).withRequestRetryBackoffLimit(0)
            .withRequestTimeout(CALL_TIMEOUT_MILLIS).build(),
    ).adapt(KubernetesClient::class.java)

    override fun list(): List<Node> = answered { api.nodes().list().items.map(::node) }

    override fun find(name: String): Optional<Node> =
        Optional.ofNullable(answered { api.nodes().withName(name).get() }?.let(::node))

    override fun block(seen: Node, maintenance: UUID): Boolean = retaint(seen) { taints ->
        val own = taints.filter { it.key == Nodes.TAINT }
        val whole = Taint(NO_SCHEDULE, Nodes.TAINT, null, maintenance.toString())
        when {
            own.any { it.value != whole.value } -> null
            own.size == 1 && own[0].effect == NO_SCHEDULE -> taints
            // Somebody can have weakened its effect, and then it is written anew.
            else -> taints - own.toSet() + whole
        }
    }

    override fun unblock(seen: Node, maintenance: UUID): Boolean = retaint(seen) { taints ->
        taints.filterNot { it.key == Nodes.TAINT && it.value == maintenance.toString() }
    }

    /**
     * Writes the taints that [change] makes of the node's own, or nothing when it answers null or the same.
     * A merge patch replaces the whole list, and the version in it makes the apiserver refuse the patch once the node changed.
     */
    private fun retaint(seen: Node, change: (List<Taint>) -> List<Taint>?): Boolean {
        val now = answered { api.nodes().withName(seen.name).get() }
            ?.takeIf { it.metadata.uid == seen.uid && it.metadata.resourceVersion == seen.version }
        val before = now?.spec?.taints.orEmpty()
        val after = now?.let { change(before) }
        return after != null && (after == before || written(seen, after))
    }

    /** False when the node is another one by now or is gone. */
    private fun written(seen: Node, taints: List<Taint>): Boolean {
        val patch = mapOf(
            "metadata" to mapOf("uid" to seen.uid, "resourceVersion" to seen.version),
            "spec" to mapOf("taints" to taints),
        )
        return try {
            answered {
                api.nodes().withName(seen.name)
                    .patch(PatchContext.of(PatchType.JSON_MERGE), api.kubernetesSerialization.asJson(patch))
            }
            true
        } catch (e: NodesUnreadableException) {
            if (e.code() == CONFLICT || e.code() == NOT_FOUND) false else throw e
        }
    }

    override fun podsOn(node: String): List<Pod> = answered {
        api.pods().inAnyNamespace().withField("spec.nodeName", node).list().items
            .filter { it.spec?.nodeName == node }
            .map { p ->
                val owner = p.metadata.ownerReferences.orEmpty().firstOrNull { it.controller == true }
                Pod(
                    p.metadata.namespace,
                    p.metadata.name,
                    p.metadata.uid,
                    owner?.kind == "DaemonSet" || p.metadata.annotations.orEmpty().containsKey(MIRROR) ||
                        p.status?.phase == "Succeeded" || p.status?.phase == "Failed",
                    owner != null,
                    p.metadata.deletionTimestamp != null,
                )
            }
    }

    /** Sent as it is, because the client's own evict answers a budget's refusal and a throttled call with the same false. */
    override fun evict(pod: Pod): Eviction {
        val eviction = mapOf(
            "apiVersion" to "policy/v1",
            "kind" to "Eviction",
            "metadata" to mapOf("name" to pod.name, "namespace" to pod.namespace),
            "deleteOptions" to mapOf("preconditions" to mapOf("uid" to pod.uid)),
        )
        return try {
            api.raw("/api/v1/namespaces/${pod.namespace}/pods/${pod.name}/eviction", "POST", eviction)
            Eviction.ACCEPTED
        } catch (e: KubernetesClientException) {
            refused(pod, e)
        }
    }

    private fun refused(pod: Pod, e: KubernetesClientException): Eviction = when {
        e.code == NOT_FOUND -> Eviction.ACCEPTED
        e.code == CONFLICT -> Eviction.CHANGED
        e.code == TOO_MANY_REQUESTS && e.status?.details?.causes.orEmpty().any { it.reason == "DisruptionBudget" } -> Eviction.HELD
        // The apiserver answers 500 for a Pod that two budgets cover, and that one must not stop the others.
        e.code == INTERNAL_ERROR || (e.code in FIRST_CALLER_ERROR until INTERNAL_ERROR && e.code != TOO_MANY_REQUESTS) -> {
            log.warn("the eviction of {} was refused: {}", pod.path(), e.message)
            Eviction.REFUSED
        }
        else -> throw ClusterUnavailableException("the Kubernetes API is unavailable", e)
    }

    /** Whatever [kube] does not call an outage is the apiserver's refusal. */
    private fun <T> answered(call: () -> T): T = try {
        kube(call)
    } catch (e: KubernetesClientException) {
        throw NodesUnreadableException(e)
    }
}

private fun NodesUnreadableException.code(): Int? = (cause as? KubernetesClientException)?.code

private fun node(n: io.fabric8.kubernetes.api.model.Node): Node {
    val taints = n.spec?.taints.orEmpty()
    val own = taints.filter { it.key == Nodes.TAINT }
    val holding = own.firstOrNull { it.effect == NO_SCHEDULE }
    return Node(
        n.metadata.name,
        n.metadata.uid,
        n.metadata.resourceVersion,
        n.status?.conditions.orEmpty().any { it.type == "Ready" && it.status == "True" },
        n.spec?.unschedulable == true,
        gpus(n.status?.capacity),
        gpus(n.status?.allocatable),
        (holding ?: own.firstOrNull())?.let { it.value.orEmpty() },
        holding != null,
        taints.map { it.key }.filter { it in FAULT_TAINTS }.distinct(),
    )
}

private fun gpus(resources: Map<String, Quantity>?): Long = resources?.get(GPU)?.numericalAmount?.toLong() ?: 0
