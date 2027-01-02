package io.github.lkhun9311.gpuaas.controlapi.maintenance

import com.fasterxml.jackson.databind.JsonNode
import com.fasterxml.jackson.databind.ObjectMapper
import io.fabric8.kubernetes.api.model.NodeBuilder
import io.fabric8.kubernetes.api.model.NodeListBuilder
import io.fabric8.kubernetes.api.model.Pod
import io.fabric8.kubernetes.api.model.PodBuilder
import io.fabric8.kubernetes.api.model.PodListBuilder
import io.fabric8.kubernetes.api.model.Quantity
import io.fabric8.kubernetes.api.model.StatusBuilder
import io.fabric8.kubernetes.api.model.Taint
import io.fabric8.kubernetes.client.KubernetesClient
import io.fabric8.kubernetes.client.server.mock.EnableKubernetesMockClient
import io.fabric8.kubernetes.client.server.mock.KubernetesMockServer
import io.github.lkhun9311.gpuaas.controlapi.maintenance.kubernetes.KubernetesNodes
import io.github.lkhun9311.gpuaas.controlapi.maintenance.port.Nodes
import io.github.lkhun9311.gpuaas.controlapi.maintenance.port.Nodes.Eviction
import io.github.lkhun9311.gpuaas.controlapi.release.ClusterUnavailableException
import java.util.UUID
import org.assertj.core.api.Assertions.assertThat
import org.assertj.core.api.Assertions.assertThatThrownBy
import org.junit.jupiter.api.Test

/**
 * What node maintenance sends to the apiserver, and how it reads the answers.
 * The stand-in answers what a test planted, so whether a real apiserver refuses a stale patch is for the kind rehearsal.
 *
 * Mutations that turn this red: leave the uid or the version out of the patch; send only the new taint; read every 429
 * as a budget's refusal; leave the uid out of the eviction.
 */
@EnableKubernetesMockClient
class KubernetesNodesTest {

    lateinit var server: KubernetesMockServer
    lateinit var client: KubernetesClient

    private val id = UUID.randomUUID()
    private val json = ObjectMapper()
    private val path = "/api/v1/nodes/gpu-1"

    private val fault = Taint("NoSchedule", "platform.lkhun9311.github.io/gpu-fault", null, "true")
    private val other = Taint("NoExecute", "example.com/other", "2027-01-02T00:00:00Z", "x")
    private fun ours(value: String = id.toString()) = Taint("NoSchedule", Nodes.TAINT, null, value)

    private fun node(vararg taints: Taint, version: String = "7") = NodeBuilder()
        .withNewMetadata().withName("gpu-1").withUid("u1").withResourceVersion(version).endMetadata()
        .withNewSpec().withTaints(*taints).endSpec()
        .withNewStatus().addToCapacity("nvidia.com/gpu", Quantity("4")).addToAllocatable("nvidia.com/gpu", Quantity("3"))
        .addNewCondition().withType("Ready").withStatus("True").endCondition().endStatus().build()

    private fun serve(vararg taints: Taint, version: String = "7") =
        server.expect().get().withPath(path).andReturn(200, node(*taints, version = version)).always()

    private fun seen() = Nodes.Node("gpu-1", "u1", "7", true, false, 4, 4, null, false, emptyList())

    private fun lastSent(): Pair<String, JsonNode> = server.lastRequest.let { it.method to json.readTree(it.body.readUtf8().ifEmpty { "null" }) }

    @Test
    fun aNodeIsReadAsItIs() {
        server.expect().get().withPath("/api/v1/nodes").andReturn(200, NodeListBuilder().withItems(node(fault, other, ours())).build()).once()
        val n = KubernetesNodes(client).list().single()
        assertThat(n).isEqualTo(Nodes.Node("gpu-1", "u1", "7", true, false, 4, 3, id.toString(), true, listOf(fault.key)))
    }

    @Test
    fun aTaintThatSomebodyWeakenedDoesNotHoldAndIsWrittenAnew() {
        val weak = Taint("PreferNoSchedule", Nodes.TAINT, null, id.toString())
        serve(weak, other)
        server.expect().patch().withPath(path).andReturn(200, node()).always()
        val nodes = KubernetesNodes(client)
        val n = nodes.find("gpu-1").get()
        assertThat(n.marks(id)).isTrue()
        assertThat(n.blockedFor(id)).isFalse()
        assertThat(nodes.block(seen(), id)).isTrue()
        assertThat(lastSent().second["spec"]["taints"].map { it["effect"].asText() to it["key"].asText() })
            .containsExactly("NoExecute" to other.key, "NoSchedule" to Nodes.TAINT)
        assertThat(nodes.unblock(seen(), id)).isTrue()
        assertThat(lastSent().second["spec"]["taints"].map { it["key"].asText() }).containsExactly(other.key)
    }

    @Test
    fun r5TheTaintGoesOnBesideTheOthersAndOnlyOnTheNodeThatWasRead() {
        serve(fault, other)
        server.expect().patch().withPath(path).andReturn(200, node()).once()
        assertThat(KubernetesNodes(client).block(seen(), id)).isTrue()
        val (method, body) = lastSent()
        assertThat(method).isEqualTo("PATCH")
        assertThat(body["metadata"]).isEqualTo(json.readTree("""{"uid":"u1","resourceVersion":"7"}"""))
        assertThat(body["spec"]["taints"].map { it["key"].asText() }).containsExactly(fault.key, other.key, Nodes.TAINT)
        assertThat(body["spec"]["taints"][1]["timeAdded"].asText()).isEqualTo("2027-01-02T00:00:00Z")
        assertThat(body["spec"]["taints"][2]["value"].asText()).isEqualTo(id.toString())
        assertThat(body["spec"].fieldNames().asSequence().toList()).containsExactly("taints")
    }

    @Test
    fun onlyItsOwnTaintComesOff() {
        serve(fault, ours())
        server.expect().patch().withPath(path).andReturn(200, node()).once()
        assertThat(KubernetesNodes(client).unblock(seen(), id)).isTrue()
        assertThat(lastSent().second["spec"]["taints"].map { it["key"].asText() }).containsExactly(fault.key)
    }

    @Test
    fun nothingIsSentWhenThereIsNothingToChange() {
        serve(ours("somebody"))
        val nodes = KubernetesNodes(client)
        assertThat(nodes.block(seen(), id)).isFalse()
        assertThat(nodes.unblock(seen(), id)).isTrue()
        assertThat(server.lastRequest.method).isEqualTo("GET")
    }

    @Test
    fun aNodeThatChangedIsLeftAlone() {
        serve(version = "8")
        assertThat(KubernetesNodes(client).block(seen(), id)).isFalse()
        assertThat(server.lastRequest.method).isEqualTo("GET")
    }

    @Test
    fun aRefusedPatchIsToldFromAMissingRight() {
        serve()
        server.expect().patch().withPath(path).andReturn(409, StatusBuilder().withCode(409).build()).once()
        assertThat(KubernetesNodes(client).block(seen(), id)).isFalse()
        server.expect().patch().withPath(path).andReturn(403, StatusBuilder().withCode(403).build()).once()
        assertThatThrownBy { KubernetesNodes(client).block(seen(), id) }.isInstanceOf(NodesUnreadableException::class.java)
    }

    private fun pod(name: String, owner: String?, change: (PodBuilder) -> PodBuilder = { it }): Pod {
        val b = PodBuilder().withNewMetadata().withName(name).withNamespace("team-a").withUid("uid-$name").endMetadata()
            .withNewSpec().withNodeName("gpu-1").endSpec().withNewStatus().withPhase("Running").endStatus()
        if (owner != null) {
            b.editMetadata().addNewOwnerReference().withKind(owner).withName("o").withController(true).endOwnerReference().endMetadata()
        }
        return change(b).build()
    }

    @Test
    fun r7WhatStaysAndWhatHasNoController() {
        server.expect().get().withPath("/api/v1/pods?fieldSelector=spec.nodeName%3Dgpu-1").andReturn(
            200,
            PodListBuilder().withItems(
                pod("engine", "ReplicaSet"),
                pod("exporter", "DaemonSet"),
                pod("static", "Node") { it.editMetadata().addToAnnotations("kubernetes.io/config.mirror", "x").endMetadata() },
                pod("done", "Job") { it.editStatus().withPhase("Succeeded").endStatus() },
                pod("bare", null),
                pod("going", "ReplicaSet") { it.editMetadata().withDeletionTimestamp("2027-01-02T00:00:00Z").endMetadata() },
            ).build(),
        ).once()
        val pods = KubernetesNodes(client).podsOn("gpu-1").associateBy { it.name }
        assertThat(pods.filterValues { it.stays }.keys).containsExactlyInAnyOrder("exporter", "static", "done")
        assertThat(pods.filterValues { !it.controlled }.keys).containsExactly("bare")
        assertThat(pods.filterValues { it.leaving }.keys).containsExactly("going")
    }

    private fun evict(code: Int, cause: String? = null): Eviction {
        val status = StatusBuilder().withCode(code)
        if (cause != null) {
            status.withNewDetails().addNewCause().withReason(cause).endCause().endDetails()
        }
        server.expect().post().withPath("/api/v1/namespaces/team-a/pods/engine/eviction").andReturn(code, status.build()).once()
        return KubernetesNodes(client).evict(Nodes.Pod("team-a", "engine", "uid-engine", false, true, false))
    }

    @Test
    fun r6AnEvictionNamesOnePodAndItsAnswerIsRead() {
        assertThat(evict(201)).isEqualTo(Eviction.ACCEPTED)
        val (method, body) = lastSent()
        assertThat(method).isEqualTo("POST")
        assertThat(body["kind"].asText()).isEqualTo("Eviction")
        assertThat(body["deleteOptions"]["preconditions"]["uid"].asText()).isEqualTo("uid-engine")
        assertThat(evict(404)).isEqualTo(Eviction.ACCEPTED)
        assertThat(evict(409)).isEqualTo(Eviction.CHANGED)
        assertThat(evict(429, "DisruptionBudget")).isEqualTo(Eviction.HELD)
        assertThat(evict(500)).`as`("two budgets cover the Pod").isEqualTo(Eviction.REFUSED)
        assertThat(evict(403)).isEqualTo(Eviction.REFUSED)
        assertThatThrownBy { evict(429) }.`as`("a throttled call").isInstanceOf(ClusterUnavailableException::class.java)
        assertThatThrownBy { evict(503) }.isInstanceOf(ClusterUnavailableException::class.java)
    }
}
