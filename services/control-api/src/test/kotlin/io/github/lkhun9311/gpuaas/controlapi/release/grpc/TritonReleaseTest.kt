package io.github.lkhun9311.gpuaas.controlapi.release.grpc

import com.fasterxml.jackson.databind.ObjectMapper
import com.sun.net.httpserver.HttpServer
import io.fabric8.kubernetes.api.model.FieldsV1
import io.fabric8.kubernetes.api.model.ManagedFieldsEntryBuilder
import io.fabric8.kubernetes.api.model.Pod
import io.fabric8.kubernetes.api.model.PodBuilder
import io.fabric8.kubernetes.api.model.PodTemplateSpec
import io.fabric8.kubernetes.api.model.VolumeMountBuilder
import io.fabric8.kubernetes.client.KubernetesClient
import io.fabric8.kubernetes.client.server.mock.EnableKubernetesMockClient
import io.fabric8.kubernetes.client.server.mock.KubernetesMockServer
import io.github.lkhun9311.gpuaas.controlapi.PostgresTest
import io.github.lkhun9311.gpuaas.controlapi.grpc.ClusterCalls
import io.github.lkhun9311.gpuaas.controlapi.grpc.GrpcServices
import io.github.lkhun9311.gpuaas.controlapi.grpc.InProcessGrpc
import io.github.lkhun9311.gpuaas.controlapi.grpc.signedIn
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.ModelReleaseServiceGrpcKt.ModelReleaseServiceCoroutineStub
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.Release
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.RolloutState
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.RolloutStatus
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.createReleaseRequest
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.deploymentRef
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.releaseSpec
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.rollbackReleaseRequest
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.streamRolloutRequest
import io.github.lkhun9311.gpuaas.controlapi.release.ModelReleaseService
import io.github.lkhun9311.gpuaas.controlapi.release.ServedRevisionService
import io.github.lkhun9311.gpuaas.controlapi.release.gateway.GatewayServedModels
import io.github.lkhun9311.gpuaas.controlapi.release.kubernetes.KubernetesEnginePods
import io.github.lkhun9311.gpuaas.controlapi.release.kubernetes.KubernetesInferenceDeployments
import io.github.lkhun9311.gpuaas.controlapi.release.kubernetes.KubernetesTenantNamespaces
import io.github.lkhun9311.gpuaas.controlapi.release.kubernetes.OPERATIONS_ANNOTATION
import io.github.lkhun9311.gpuaas.controlapi.release.kubernetes.PREVIOUS_RELEASE_ANNOTATION
import io.github.lkhun9311.gpuaas.controlapi.release.kubernetes.RELEASE_ANNOTATION
import io.github.lkhun9311.gpuaas.controlapi.release.port.ReleaseJournal
import io.github.lkhun9311.gpuaas.controlapi.security.TestAccess
import io.grpc.Status
import io.grpc.StatusException
import java.io.File
import java.net.InetSocketAddress
import java.security.MessageDigest
import java.time.Duration
import java.util.HexFormat
import java.util.UUID
import kotlinx.coroutines.runBlocking
import org.assertj.core.api.Assertions.assertThat
import org.junit.jupiter.api.AfterEach
import org.junit.jupiter.api.BeforeEach
import org.junit.jupiter.api.Test
import org.springframework.beans.factory.annotation.Autowired

private const val MODEL_JSON = "platform.lkhun9311.github.io/triton-model.json"
private const val CONFIG = "platform.lkhun9311.github.io/triton-config.pbtxt"

/** The mock apiserver stamps a Pod with the time of the test, so these lie on either side of any; KubernetesAdaptersTest has the boundary. */
private const val BEFORE = "2020-01-01T00:00:00Z"
private const val AFTER = "2100-01-01T00:00:00Z"
private val OLD = "a".repeat(40)
private val NEW = "b".repeat(40)

/**
 * A release and a rollback on a Triton engine, held to the revision each replica was given.
 *
 * Every Pod is the operator's own rendering (internal/controller/testdata/triton-pod-template.golden.json) with a
 * revision put in, and the gateway answers as Triton's frontend makes it: the served name, and no address or revision.
 * The mutations that turn each case red are in docs/superpowers/specs/2026-12-28-triton-served-revision-design.md.
 */
@EnableKubernetesMockClient(crud = true)
class TritonReleaseTest : PostgresTest() {

    @Autowired lateinit var production: GrpcServices

    @Autowired lateinit var journal: ReleaseJournal

    lateinit var client: KubernetesClient

    lateinit var mockServer: KubernetesMockServer

    private lateinit var cluster: ReleaseCluster
    private lateinit var gateway: HttpServer
    private lateinit var server: InProcessGrpc
    private lateinit var stub: ModelReleaseServiceCoroutineStub

    private val json = ObjectMapper()
    private val key = "gpk_" + UUID.randomUUID()
    private val pods = LinkedHashMap<String, String>()
    private val template: PodTemplateSpec =
        json.readValue(File("../../internal/controller/testdata/triton-pod-template.golden.json"), PodTemplateSpec::class.java)

    @BeforeEach
    fun start() {
        cluster = ReleaseCluster(client)
        cluster.tenant()
        cluster.deployment(image = template.spec.containers[0].image)
        cluster.editSpec {
            it["model"] = mutableMapOf("name" to "chat", "storageUri" to "hf://org/model")
            it["engine"] = mutableMapOf(
                "triton" to mutableMapOf("profile" to "26.10-vllm-a10g", "modelRevision" to OLD, "defaultMaxTokens" to 1024),
            )
        }
        ready()
        gateway = HttpServer.create(InetSocketAddress("127.0.0.1", 0), 0)
        gateway.createContext("/") { exchange ->
            val o = cluster.get()
            val body = json.writeValueAsBytes(
                mapOf(
                    "namespace" to "serving-a", "name" to "chat", "uid" to o.metadata.uid, "generation" to o.metadata.generation,
                    "model" to "chat", "uncovered" to emptyList<String>(), "refusal" to "",
                    "replicas" to pods.map { (pod, uid) ->
                        mapOf("pod" to pod, "podUID" to uid, "draining" to false, "answered" to true, "model" to "chat")
                    },
                ),
            )
            exchange.sendResponseHeaders(200, body.size.toLong())
            exchange.responseBody.use { it.write(body) }
        }
        gateway.start()
        val deployments = KubernetesInferenceDeployments(client)
        val releases = ModelReleaseService(deployments, KubernetesTenantNamespaces(client), journal, TestAccess.byRole())
        val served = ServedRevisionService(
            releases, deployments, GatewayServedModels("http://127.0.0.1:${gateway.address.port}"), KubernetesEnginePods(client),
        )
        val service = ModelReleaseGrpcService(
            releases, served, journal, ClusterCalls(Duration.ofMillis(800)), Duration.ofMillis(900), Duration.ofMillis(20),
            Duration.ofMillis(20),
        )
        server = InProcessGrpc(GrpcServices(listOf(service), production.auth))
        stub = ModelReleaseServiceCoroutineStub(server.channel)
    }

    @AfterEach
    fun stop() {
        server.close()
        gateway.stop(0)
    }

    @Suppress("UNCHECKED_CAST")
    private fun ready() {
        cluster.ready()
        cluster.edit { (it.additionalProperties["status"] as MutableMap<String, Any?>)["readyReplicas"] = 2 }
    }

    /** The Pod the operator renders for [revision], as the ReplicaSet's controller created it, and then [change]d. */
    private fun replica(pod: String, revision: String, change: (Pod) -> Unit = {}) {
        client.pods().inNamespace("serving-a").withName(pod).delete()
        val p = PodBuilder().withMetadata(template.metadata).withSpec(template.spec).build()
            .let { json.readValue(json.writeValueAsString(it), Pod::class.java) }
        p.metadata.name = pod
        p.metadata.annotations[MODEL_JSON] = p.metadata.annotations.getValue(MODEL_JSON).replace(OLD, revision)
        p.metadata.managedFields = listOf(wrote("kube-controller-manager", BEFORE, MODEL_JSON, CONFIG))
        change(p)
        pods[pod] = client.pods().inNamespace("serving-a").resource(p).create().metadata.uid
    }

    private fun wrote(manager: String, at: String, vararg annotations: String) =
        ManagedFieldsEntryBuilder().withManager(manager).withOperation("Update").withTime(at).withFieldsV1(
            FieldsV1().apply {
                setAdditionalProperty("f:metadata", mapOf("f:annotations" to annotations.associate { "f:$it" to emptyMap<String, Any>() }))
                // Only the note of whoever created the Pod holds its containers.
                if (manager == "kube-controller-manager") setAdditionalProperty("f:spec", mapOf("f:containers" to emptyMap<String, Any>()))
            },
        ).build()

    private fun create(revision: String, uri: String = "hf://org/model", operation: String = "", from: Long = 0): Release = runBlocking {
        stub.createRelease(
            createReleaseRequest {
                deployment = chat
                release = releaseSpec {
                    releaseId = "r2"
                    storageUri = uri
                    modelRevision = revision
                }
                if (operation.isNotEmpty()) {
                    operationId = operation
                    expectedUid = cluster.uid()
                    expectedGeneration = from
                }
            },
            signedIn("alice"),
        )
    }

    private fun rollback(): Release =
        runBlocking { stub.rollbackRelease(rollbackReleaseRequest { deployment = chat }, signedIn("alice")) }

    private val chat = deploymentRef {
        namespace = "serving-a"
        name = "chat"
    }

    private data class Ended(val messages: List<RolloutStatus>, val status: Status) {
        val states get() = messages.map { it.state }
        val served get() = messages.last().served
    }

    private fun follow(): Ended = runBlocking {
        val seen = ArrayList<RolloutStatus>()
        val end = try {
            stub.streamRollout(
                streamRolloutRequest {
                    deployment = chat
                    tenantApiKey = key
                },
                signedIn("victor"),
            ).collect { seen += it }
            Status.OK
        } catch (e: StatusException) {
            e.status
        }
        Ended(seen, end)
    }

    @Suppress("UNCHECKED_CAST")
    private fun engine() = (cluster.get().additionalProperties["spec"] as Map<String, Any?>)["engine"] as Map<String, Map<String, Any?>>

    private fun assertReady(revision: String) {
        val e = follow()
        assertThat(e.states).describedAs(e.served.reason).containsExactly(RolloutState.ROLLOUT_STATE_READY)
        assertThat(e.served.replicasList.map { it.modelRevision }).containsExactly(revision, revision)
    }

    private fun assertKeptOut(state: RolloutState, reason: String): Ended {
        val e = follow()
        assertThat(e.states).describedAs(e.served.reason).containsOnly(state)
        assertThat(e.served.reason).contains(reason).doesNotContain("chat-a")
        assertThat(e.status.code).isEqualTo(Status.Code.DEADLINE_EXCEEDED)
        return e
    }

    @Test
    fun aReleaseIsReadyOnceEveryReplicaWasGivenItsRevisionAndARollbackIsHeldToTheSame() {
        val released = create(NEW)
        assertThat(released.current.modelRevision).isEqualTo(NEW)
        assertThat(released.previous.modelRevision).isEqualTo(OLD)
        // A vllm block beside the triton one would be refused by the CRD, and the release with it.
        assertThat(engine().keys).containsExactly("triton")
        assertThat(engine().getValue("triton")).containsEntry("modelRevision", NEW).containsEntry("defaultMaxTokens", 1024)
        ready()
        replica("chat-a", NEW)
        replica("chat-b", OLD)
        val e = assertKeptOut(RolloutState.ROLLOUT_STATE_SERVED_MISMATCH, "chat-b: its engine was started with revision $OLD, not $NEW")
        assertThat(e.served.replicasList.filter { it.differs }.map { it.pod }).containsExactly("chat-b")
        replica("chat-b", NEW)
        assertReady(NEW)

        assertThat(rollback().current.modelRevision).isEqualTo(OLD)
        assertThat(engine().getValue("triton")).containsEntry("modelRevision", OLD)
        ready()
        replica("chat-a", OLD)
        assertKeptOut(RolloutState.ROLLOUT_STATE_SERVED_MISMATCH, "chat-b: its engine was started with revision $NEW, not $OLD")
        replica("chat-b", OLD) { it.metadata.managedFields = emptyList() }
        assertKeptOut(RolloutState.ROLLOUT_STATE_UNVERIFIED, "chat-b: ")
        replica("chat-b", OLD)
        assertReady(OLD)
    }

    /** What the Pod's object says now is evidence only for what the engine read when it started. */
    @Test
    fun aReplicaThatCannotProveItsRevisionIsUnverifiedAndSaysWhatIsMissing() {
        val container = { p: Pod -> p.spec.containers[0] }
        fun json(p: Pod, change: (String) -> String) {
            p.metadata.annotations[MODEL_JSON] = change(p.metadata.annotations.getValue(MODEL_JSON))
        }
        val cases = mapOf<String, (Pod) -> Unit>(
            "was written after the Pod was created" to { p ->
                p.metadata.managedFields = listOf(
                    wrote("kube-controller-manager", BEFORE, CONFIG), wrote("kubectl-annotate", AFTER, MODEL_JSON),
                )
            },
            // Both times are whole seconds, so an edit right after the creation can carry the same one.
            "not written by whoever created the Pod" to { p ->
                p.metadata.managedFields = listOf(
                    wrote("kube-controller-manager", BEFORE, CONFIG), wrote("kubectl-annotate", BEFORE, MODEL_JSON),
                )
            },
            "does not say when" to { p -> p.metadata.managedFields = listOf(wrote("kube-controller-manager", BEFORE, CONFIG)) },
            "its model.json names no revision" to { p -> json(p) { it.replace("\"revision\":\"$OLD\",", "") } },
            "/models/chat/1/model.json" to { p -> p.spec.volumes.removeIf { it.name == "triton-repo" } },
            "/models/chat/2" to { p ->
                container(p).volumeMounts.add(VolumeMountBuilder().withName("hf-cache").withMountPath("/models/chat/2").build())
            },
            "\"load_format\"" to { p -> json(p) { it.replaceFirst("{", "{\"load_format\":\"dummy\",") } },
            "command of its own" to { p -> container(p).command = listOf("sh") },
        )
        replica("chat-a", OLD)
        for ((reason, change) in cases) {
            replica("chat-b", OLD, change)
            val e = assertKeptOut(RolloutState.ROLLOUT_STATE_UNVERIFIED, reason)
            assertThat(e.served.replicasList.filter { it.differs }).describedAs(reason).isEmpty()
        }
    }

    /** The kept release is not what preceded one whose revision was changed by somebody else. */
    @Test
    fun aRollbackAfterAnOutsideRevisionChangeIsRefused() {
        create(NEW)
        @Suppress("UNCHECKED_CAST")
        cluster.editSpec { ((it["engine"] as MutableMap<String, Any?>)["triton"] as MutableMap<String, Any?>)["modelRevision"] = "c".repeat(40) }
        val refused = runCatching { rollback() }.exceptionOrNull() as StatusException
        assertThat(refused.status.code).isEqualTo(Status.Code.FAILED_PRECONDITION)
        assertThat(refused.status.description).contains("changed outside this API")
    }

    /**
     * Before Triton's revision was part of a release, a record gave the release none and held it in the runtime.
     * The records are put back into that form here, which a run of the code before this change printed.
     */
    @Test
    fun aRecordFromBeforeTheRevisionWasPartOfOneStillRollsBackAndAnswersItsRetry() {
        val from = cluster.generation()
        val first = create("", "hf://org/next", "op-1", from)
        asRecordedBefore()
        ready()

        val retried = create("", "hf://org/next", "op-1", from)
        assertThat(retried).isEqualTo(first)
        assertThat(retried.previous.modelRevision).isEqualTo(OLD)
        assertThat(cluster.generation()).isEqualTo(first.generation)

        val back = rollback()
        assertThat(back.current.storageUri).isEqualTo("hf://org/model")
        assertThat(back.current.modelRevision).isEqualTo(OLD)
        assertThat(engine().getValue("triton")).containsEntry("modelRevision", OLD)
    }

    /** The revision a record holds in its runtime is what it was released with, and not what the spec says now. */
    @Test
    fun aRecordFromBeforeDoesNotVouchForARevisionChangedSince() {
        create("", "hf://org/next")
        asRecordedBefore()
        @Suppress("UNCHECKED_CAST")
        cluster.editSpec { ((it["engine"] as MutableMap<String, Any?>)["triton"] as MutableMap<String, Any?>)["modelRevision"] = NEW }
        val refused = runCatching { rollback() }.exceptionOrNull() as StatusException
        assertThat(refused.status.code).isEqualTo(Status.Code.FAILED_PRECONDITION)
    }

    /** A write that admission turned into no change left the name of what serves under a digest without the revision. */
    @Test
    fun theNameThatStandsInARecordFromBeforeIsKept() {
        val fields = sortedMapOf("id" to "r1", "storageUri" to "hf://org/model", "image" to cluster.image(), "modelRevision" to "")
        val digest = HexFormat.of().formatHex(MessageDigest.getInstance("SHA-256").digest(json.writeValueAsBytes(fields)))
        create("", "hf://org/next")
        asRecordedBefore()
        cluster.editSpec { it["model"] = mutableMapOf("name" to "chat", "storageUri" to "hf://org/model") }
        ready()
        cluster.edit {
            val record = json.readValue(it.metadata.annotations.getValue(RELEASE_ANNOTATION), Map::class.java)
            val note = mapOf("generation" to it.metadata.generation, "digest" to digest, "attempt" to "a", "id" to "r1")
            it.metadata.annotations[RELEASE_ANNOTATION] = json.writeValueAsString(record + ("standing" to note))
        }
        assertThat(create(NEW).previous.releaseId).isEqualTo("r1")
    }

    @Suppress("UNCHECKED_CAST")
    private fun asRecordedBefore() = cluster.edit {
        val a = it.metadata.annotations
        fun without(release: Any?) = (release as Map<String, Any?>) + ("modelRevision" to "")
        val record = without(json.readValue(a.getValue(RELEASE_ANNOTATION), Map::class.java))
        val spec = it.additionalProperties["spec"] as Map<String, Any?>
        val runtime = json.writeValueAsString(mapOf("engine" to mapOf("triton" to (engine().getValue("triton")).toSortedMap())))
        assertThat(spec).doesNotContainKeys("admission", "port")
        a[RELEASE_ANNOTATION] = json.writeValueAsString(record + ("runtime" to runtime))
        a[PREVIOUS_RELEASE_ANNOTATION] = json.writeValueAsString(without(json.readValue(a.getValue(PREVIOUS_RELEASE_ANNOTATION), Map::class.java)))
        val history = json.readValue(a.getValue(OPERATIONS_ANNOTATION), Map::class.java) as Map<String, Any?>
        val operations = (history["operations"] as List<Map<String, Any?>>).map { o ->
            o + mapOf("current" to without(o["current"]), "previous" to without(o["previous"]))
        }
        a[OPERATIONS_ANNOTATION] = json.writeValueAsString(history + ("operations" to operations))
    }
}
