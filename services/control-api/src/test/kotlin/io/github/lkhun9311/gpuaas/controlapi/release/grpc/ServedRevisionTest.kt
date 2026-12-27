package io.github.lkhun9311.gpuaas.controlapi.release.grpc

import com.fasterxml.jackson.databind.ObjectMapper
import com.sun.net.httpserver.HttpServer
import io.fabric8.kubernetes.api.model.ContainerBuilder
import io.fabric8.kubernetes.api.model.PodBuilder
import io.fabric8.kubernetes.client.KubernetesClient
import io.fabric8.kubernetes.client.server.mock.EnableKubernetesMockClient
import io.fabric8.kubernetes.client.server.mock.KubernetesMockServer
import io.github.lkhun9311.gpuaas.controlapi.PostgresTest
import io.github.lkhun9311.gpuaas.controlapi.grpc.ClusterCalls
import io.github.lkhun9311.gpuaas.controlapi.grpc.GrpcProperties
import io.github.lkhun9311.gpuaas.controlapi.grpc.GrpcServerConfig
import io.github.lkhun9311.gpuaas.controlapi.grpc.GrpcServices
import io.github.lkhun9311.gpuaas.controlapi.grpc.InProcessGrpc
import io.github.lkhun9311.gpuaas.controlapi.grpc.signedIn
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.ModelReleaseServiceGrpcKt.ModelReleaseServiceCoroutineStub
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.RolloutState
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.RolloutStatus
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.deploymentRef
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.streamRolloutRequest
import io.github.lkhun9311.gpuaas.controlapi.release.ModelReleaseService
import io.github.lkhun9311.gpuaas.controlapi.release.RolloutStatus as Domain
import io.github.lkhun9311.gpuaas.controlapi.release.ServedRevisionService
import io.github.lkhun9311.gpuaas.controlapi.release.TenantApiKey
import io.github.lkhun9311.gpuaas.controlapi.release.gateway.GatewayServedModels
import io.github.lkhun9311.gpuaas.controlapi.release.kubernetes.KubernetesEnginePods
import io.github.lkhun9311.gpuaas.controlapi.release.kubernetes.KubernetesInferenceDeployments
import io.github.lkhun9311.gpuaas.controlapi.release.kubernetes.KubernetesTenantNamespaces
import io.github.lkhun9311.gpuaas.controlapi.release.port.ReleaseJournal
import io.github.lkhun9311.gpuaas.controlapi.release.port.ServedRevisionUseCase
import io.github.lkhun9311.gpuaas.controlapi.security.Caller
import io.github.lkhun9311.gpuaas.controlapi.security.TestAccess
import io.grpc.Status
import io.grpc.StatusException
import java.net.InetSocketAddress
import java.time.Duration
import java.util.UUID
import java.util.concurrent.CopyOnWriteArrayList
import kotlinx.coroutines.runBlocking
import org.assertj.core.api.Assertions.assertThat
import org.assertj.core.api.Assertions.assertThatThrownBy
import org.junit.jupiter.api.AfterEach
import org.junit.jupiter.api.BeforeEach
import org.junit.jupiter.api.Test
import org.junit.jupiter.api.extension.ExtendWith
import org.springframework.beans.factory.annotation.Autowired
import org.springframework.boot.test.system.CapturedOutput
import org.springframework.boot.test.system.OutputCaptureExtension

private const val R1 = "stub://chat/r1"
private const val OLD = "stub://chat/r0"

/**
 * StreamRollout over the real check: the gateway is an HTTP server that answers as internal/gateway/servedrevision.go does,
 * and the Pods are objects on the mock apiserver.
 *
 * Every case starts from a deployment the controller calls Ready with two replicas, which is all READY needed before.
 * The mutations that turn each case red are listed in docs/superpowers/specs/2026-12-26-served-revision-check-design.md.
 */
@EnableKubernetesMockClient(crud = true)
class ServedRevisionTest : PostgresTest() {

    @Autowired lateinit var production: GrpcServices

    @Autowired lateinit var journal: ReleaseJournal

    lateinit var client: KubernetesClient

    lateinit var mockServer: KubernetesMockServer

    private lateinit var cluster: ReleaseCluster
    private lateinit var gateway: HttpServer
    private lateinit var server: InProcessGrpc
    private lateinit var stub: ModelReleaseServiceCoroutineStub

    /** Made for each test, so no key that looks real is committed. */
    private val key = "gpk_" + UUID.randomUUID()
    private val asked = CopyOnWriteArrayList<String>()
    private val replicas = LinkedHashMap<String, MutableMap<String, Any?>>()

    /** Runs when the gateway is asked, before it answers. */
    @Volatile private var onAsk: (Int) -> Unit = {}

    /** The gateway's answer, for a case that changes more than its replicas. */
    @Volatile private var answer: (MutableMap<String, Any?>) -> Unit = {}

    /** The answer as sent, for a case no JSON writer would produce. */
    @Volatile private var raw: (String) -> String = { it }

    @Volatile private var status = 200

    @BeforeEach
    fun start() {
        cluster = ReleaseCluster(client)
        cluster.tenant()
        cluster.deployment()
        ready(2)
        replica("chat-a")
        replica("chat-b")
        gateway = HttpServer.create(InetSocketAddress("127.0.0.1", 0), 0)
        gateway.createContext("/") { exchange ->
            asked += exchange.requestURI.path + " " + exchange.requestHeaders.getFirst("Authorization")
            onAsk(asked.size)
            val o = cluster.get()
            val body = mutableMapOf<String, Any?>(
                "namespace" to "serving-a", "name" to "chat", "uid" to o.metadata.uid, "generation" to o.metadata.generation,
                "model" to "chat", "uncovered" to emptyList<String>(), "refusal" to "",
                "replicas" to replicas.values.toList(),
            )
            answer(body)
            val bytes = raw(ObjectMapper().writeValueAsString(body)).toByteArray()
            exchange.sendResponseHeaders(status, bytes.size.toLong())
            exchange.responseBody.use { it.write(bytes) }
        }
        gateway.start()
        serve("http://127.0.0.1:${gateway.address.port}")
    }

    @AfterEach
    fun stop() {
        server.close()
        gateway.stop(0)
    }

    private fun serve(url: String, streamFor: Duration = Duration.ofMillis(900), callFor: Duration = Duration.ofMillis(800)) {
        val deployments = KubernetesInferenceDeployments(client)
        val releases = ModelReleaseService(deployments, KubernetesTenantNamespaces(client), journal, TestAccess.byRole())
        val served = ServedRevisionService(releases, deployments, GatewayServedModels(url), KubernetesEnginePods(client))
        val service = ModelReleaseGrpcService(
            releases, served, journal, ClusterCalls(callFor), streamFor, Duration.ofMillis(20), Duration.ofMillis(20),
        )
        server = InProcessGrpc(GrpcServices(listOf(service), production.auth))
        stub = ModelReleaseServiceCoroutineStub(server.channel)
    }

    /** The controller's Ready with this many ready replicas. */
    @Suppress("UNCHECKED_CAST")
    private fun ready(count: Int) {
        cluster.ready()
        cluster.edit { (it.additionalProperties["status"] as MutableMap<String, Any?>)["readyReplicas"] = count }
    }

    /** One replica: what its engine says through the gateway, and the Pod it runs in. */
    private fun replica(
        pod: String,
        artifact: String = R1,
        args: List<String> = listOf("--model", "chat", "--model-path", R1),
        image: String = "engine:v1",
        revision: String = "",
        init: List<String> = emptyList(),
        sidecar: String? = null,
        sidecarName: String = "sidecar",
    ) {
        client.pods().inNamespace("serving-a").withName(pod).delete()
        val containers = listOfNotNull(
            sidecar?.let { ContainerBuilder().withName(sidecarName).withImage(it).build() },
            ContainerBuilder().withName("server").withImage(image).withArgs(args).build(),
        )
        val created = client.pods().inNamespace("serving-a").resource(
            PodBuilder().withNewMetadata().withName(pod).endMetadata()
                .withNewSpec().withContainers(containers)
                .addNewInitContainer().withName("model-fetch").withArgs(init).endInitContainer().endSpec()
                .withNewStatus().addNewContainerStatus().withName("server").withImageID("sha256:of-$pod").endContainerStatus().endStatus()
                .build(),
        ).create()
        replicas[pod] = mutableMapOf(
            "pod" to pod, "podUID" to created.metadata.uid, "draining" to false, "answered" to true, "model" to "chat",
            "artifact" to artifact, "revision" to revision,
        )
    }

    private data class Ended(val messages: List<RolloutStatus>, val status: Status) {
        val states get() = messages.map { it.state }
        val last get() = messages.last()
    }

    private fun follow(tenantKey: String = key, user: String = "victor"): Ended = runBlocking {
        val seen = ArrayList<RolloutStatus>()
        val end = try {
            stub.streamRollout(
                streamRolloutRequest {
                    deployment = deploymentRef {
                        namespace = "serving-a"
                        name = "chat"
                    }
                    tenantApiKey = tenantKey
                },
                signedIn(user),
            ).collect { seen += it }
            Status.OK
        } catch (e: StatusException) {
            e.status
        }
        Ended(seen, end)
    }

    /** A stream that never reached READY and ended at the server's cap, as a replica that never changes leaves it. */
    private fun assertKeptOut(e: Ended, state: RolloutState, reason: String) {
        assertThat(e.states).containsOnly(state)
        assertThat(e.last.served.reason).contains(reason)
        assertThat(e.status.code).isEqualTo(Status.Code.DEADLINE_EXCEEDED)
    }

    @Test
    fun readyNeedsEveryReplicaToServeTheReleaseAndIsAskedWithTheTenantsKey() {
        val e = follow()

        assertThat(e.states).describedAs(e.status.toString()).containsExactly(RolloutState.ROLLOUT_STATE_READY)
        assertThat(e.status.code).isEqualTo(Status.Code.OK)
        assertThat(asked).containsExactly("/v1/gpuaas/deployments/chat/served-revision Bearer $key")
        assertThat(e.last.served.reason).isEmpty()
        assertThat(e.last.served.replicasList.map { it.pod to it.matches }).containsExactly("chat-a" to true, "chat-b" to true)
        assertThat(e.last.served.getReplicas(0).imageId).isEqualTo("sha256:of-chat-a")
        assertThat(e.last.served.getReplicas(0).storageUri).isEqualTo(R1)
    }

    /** The issue's own case: Kubernetes says Ready while one replica still serves the revision before. */
    @Test
    fun aReadyReplicaThatServesThePreviousRevisionKeepsTheReleaseOutOfReadyAndIsNamed() {
        replica("chat-b", artifact = OLD, args = listOf("--model", "chat", "--model-path", OLD))

        val e = follow()

        assertKeptOut(e, RolloutState.ROLLOUT_STATE_SERVED_MISMATCH, "chat-b: the engine serves $OLD, not $R1")
        assertThat(e.last.served.reason).doesNotContain("chat-a")
        assertThat(e.last.served.replicasList.filter { !it.matches }.map { it.pod }).containsExactly("chat-b")
        assertThat(e.last.served.replicasList.filter { it.differs }.map { it.pod }).containsExactly("chat-b")
        assertThat(e.last.phase).isEqualTo("Ready")
    }

    @Test
    fun theStreamReachesReadyOnceTheOldReplicaIsGone() {
        replica("chat-b", artifact = OLD, args = listOf("--model", "chat", "--model-path", OLD))
        onAsk = { n -> if (n == 3) replica("chat-b") }

        val e = follow()

        assertThat(e.states).containsExactly(RolloutState.ROLLOUT_STATE_SERVED_MISMATCH, RolloutState.ROLLOUT_STATE_READY)
        assertThat(e.status.code).isEqualTo(Status.Code.OK)
    }

    /** vLLM names the repository and no revision, so the revision its Pod was started with is the evidence. */
    @Test
    fun anEngineThatReportsNoRevisionIsHeldToTheOneItsPodWasStartedWith() {
        val want = "a".repeat(40)
        val old = "b".repeat(40)
        cluster.editSpec {
            (it["model"] as MutableMap<String, Any?>)["storageUri"] = "hf://org/model"
            it["engine"] = mutableMapOf("vllm" to mutableMapOf("modelRevision" to want))
        }
        ready(2)
        fun vllm(pod: String, vararg flags: String) =
            replica(pod, artifact = "org/model", args = listOf("org/model", "--served-model-name=chat", *flags))
        vllm("chat-a", "--revision=$want", "--tokenizer-revision=$want")
        vllm("chat-b", "--revision", old)
        assertKeptOut(follow(), RolloutState.ROLLOUT_STATE_SERVED_MISMATCH, "chat-b: its engine was started with revision $old")

        vllm("chat-b")
        assertKeptOut(follow(), RolloutState.ROLLOUT_STATE_UNVERIFIED, "chat-b: its command line names no revision")

        vllm("chat-b", "--revision=$want")
        val e = follow()
        assertThat(e.states).containsExactly(RolloutState.ROLLOUT_STATE_READY)
        assertThat(e.last.served.replicasList.map { it.modelRevision }).containsExactly(want, want)

        replica("chat-b", artifact = "org/model", args = listOf("org/model", "--served-model-name=chat", "--revision=$want"), revision = old)
        assertKeptOut(follow(), RolloutState.ROLLOUT_STATE_SERVED_MISMATCH, "chat-b: the engine serves revision $old")
    }

    /** Triton's frontend and others name nothing there, and the command line the Pod was started with is the evidence. */
    @Test
    fun anEngineThatNamesNoAddressIsHeldToItsPodsCommandLine() {
        replica("chat-b", artifact = "", args = listOf("--model", "chat", "--model-path", OLD))
        assertKeptOut(follow(), RolloutState.ROLLOUT_STATE_SERVED_MISMATCH, "chat-b: its engine was started with model $OLD")

        replica("chat-b", artifact = "")
        assertThat(follow().states).containsExactly(RolloutState.ROLLOUT_STATE_READY)
    }

    /** The new address in any other place, here the served name, says nothing about what a stale engine loaded. */
    @Test
    fun theNewAddressAsAServedNameDoesNotVouchForAnEngineOnTheOldOne() {
        val want = "a".repeat(40)
        cluster.editSpec {
            it["model"] = mutableMapOf("name" to "org/new", "storageUri" to "hf://org/new")
            it["engine"] = mutableMapOf("vllm" to mutableMapOf("modelRevision" to want))
        }
        ready(2)
        answer = { body ->
            body["model"] = "org/new"
            replicas.values.forEach { it["model"] = "org/new" }
        }
        fun vllm(pod: String, model: String, name: String = "org/new") =
            replica(pod, artifact = "", args = listOf(model, "--served-model-name=$name", "--revision=$want"))
        vllm("chat-a", "org/new")
        vllm("chat-b", "org/old")
        assertKeptOut(follow(), RolloutState.ROLLOUT_STATE_SERVED_MISMATCH, "chat-b: its engine was started with model org/old, not org/new")
        vllm("chat-b", "org/new", name = "org/old")
        assertKeptOut(follow(), RolloutState.ROLLOUT_STATE_SERVED_MISMATCH, "chat-b: its engine was started to serve org/old, not org/new")
        replica("chat-b", artifact = "", args = listOf("org/new", "--served-model-name=org/new", "--revision=$want", "--config=x.yaml"))
        assertKeptOut(follow(), RolloutState.ROLLOUT_STATE_UNVERIFIED, "chat-b: its command line cannot be read")
        vllm("chat-b", "org/new")
        assertThat(follow().states).containsExactly(RolloutState.ROLLOUT_STATE_READY)

        // An engine this service has no grammar for proves nothing by its command line.
        cluster.editSpec { it["engine"] = mutableMapOf("triton" to mapOf<String, Any?>()) }
        ready(2)
        assertKeptOut(follow(), RolloutState.ROLLOUT_STATE_UNVERIFIED, "is not one whose command line this service reads")
    }

    /** Only a rendered engine is handed the address without its scheme, so from any other that is another address. */
    @Test
    fun theGenericEngineIsHeldToTheAddressAsTheReleaseGivesIt() {
        val uri = "hf://org/model"
        cluster.editSpec { (it["model"] as MutableMap<String, Any?>)["storageUri"] = uri }
        ready(2)
        val args = listOf("--model", "chat", "--model-path", uri)
        replica("chat-a", artifact = uri, args = args)
        replica("chat-b", artifact = "org/model", args = args)
        assertKeptOut(follow(), RolloutState.ROLLOUT_STATE_SERVED_MISMATCH, "chat-b: the engine serves org/model, not $uri")
        // Spelled alike it is no mismatch, and still no evidence, because the release names no commit.
        replica("chat-b", artifact = uri, args = args)
        assertKeptOut(follow(), RolloutState.ROLLOUT_STATE_UNVERIFIED, "no commit or manifest says what $uri holds")
    }

    /** SGLang repeats the served name, and vLLM names a repository there that can be the one before, spelled the same. */
    @Test
    fun aServedNameInPlaceOfTheAddressProvesNothing() {
        replica("chat-b", artifact = "chat")
        assertKeptOut(follow(), RolloutState.ROLLOUT_STATE_UNVERIFIED, "chat-b: the engine gives its served name")
    }

    /** Files re-uploaded under one address differ only in their digest, and the engine names just the directory. */
    @Test
    fun aDownloadedModelIsHeldToTheManifestItsPodFetched() {
        val want = "c".repeat(64)
        val old = "d".repeat(64)
        cluster.editSpec { (it["model"] as MutableMap<String, Any?>)["manifestSHA256"] = want }
        ready(2)
        fun pinned(directory: String) = listOf("--model", "chat", "--model-path", directory)
        fun fetched(pod: String, digest: String) =
            replica(pod, artifact = "/model", args = pinned("/model"), init = listOf("--uri=$R1", "--manifest-sha256=$digest", "--dir=/model"))
        fetched("chat-a", want)
        fetched("chat-b", old)
        assertKeptOut(follow(), RolloutState.ROLLOUT_STATE_SERVED_MISMATCH, "chat-b: its Pod downloaded manifest $old, not $want")

        fetched("chat-b", want)
        assertThat(follow().states).containsExactly(RolloutState.ROLLOUT_STATE_READY)
        assertThat(follow().last.served.getReplicas(0).storageUri).isEqualTo("/model")

        val init = listOf("--uri=$R1", "--manifest-sha256=$want", "--dir=/model")
        replica("chat-b", artifact = "/model", args = pinned("/model"), init = listOf("--uri=$OLD") + init.drop(1))
        assertKeptOut(follow(), RolloutState.ROLLOUT_STATE_SERVED_MISMATCH, "chat-b: its Pod downloaded $OLD, not $R1")
        replica("chat-b", artifact = "/model", args = pinned("/model"))
        assertKeptOut(follow(), RolloutState.ROLLOUT_STATE_UNVERIFIED, "chat-b: its downloader's command line cannot be read")
        replica("chat-b", artifact = "/old-model", args = pinned("/model"), init = init)
        assertKeptOut(follow(), RolloutState.ROLLOUT_STATE_SERVED_MISMATCH, "chat-b: the engine serves /old-model")
        replica("chat-b", artifact = "", args = pinned("/old-model"), init = init)
        assertKeptOut(follow(), RolloutState.ROLLOUT_STATE_SERVED_MISMATCH, "chat-b: its engine was started with model /old-model, not /model")
    }

    /** Without a manifest nobody held the directory's files to anything, so its name is no evidence of the release. */
    @Test
    fun aDirectoryWithNoManifestProvesNothing() {
        replica("chat-b", artifact = "/model")
        assertKeptOut(follow(), RolloutState.ROLLOUT_STATE_UNVERIFIED, "chat-b: the engine loaded the directory /model")
    }

    /** The release says nothing about a revision, so one that is named is neither confirmed nor refuted by it. */
    @Test
    fun aRevisionTheReleaseDoesNotNameIsUnverified() {
        replica("chat-b", revision = "abc")
        assertKeptOut(follow(), RolloutState.ROLLOUT_STATE_UNVERIFIED, "chat-b: it names revision abc")
        replica("chat-b", args = listOf("--model=chat", "--model-path", R1, "--revision=def"))
        assertKeptOut(follow(), RolloutState.ROLLOUT_STATE_UNVERIFIED, "chat-b: it names revision def")
    }

    /** The old Pod of a surge rollout still answers while it drains, and no Deployment count includes it. */
    @Test
    fun anOldReplicaThatIsStillDrainingKeepsTheReleaseOutOfReady() {
        replica("chat-old", artifact = OLD, args = listOf("--model=chat", "--model-path", OLD))
        replicas["chat-old"]!!["draining"] = true
        assertKeptOut(follow(), RolloutState.ROLLOUT_STATE_SERVED_MISMATCH, "chat-old (being deleted): the engine serves $OLD")

        onAsk = { replicas.remove("chat-old") }
        assertThat(follow().states).containsExactly(RolloutState.ROLLOUT_STATE_READY)
    }

    @Test
    fun aDrainingReplicaStandsInForNoneThatIsMissing() {
        replicas["chat-b"]!!["draining"] = true
        assertKeptOut(follow(), RolloutState.ROLLOUT_STATE_UNVERIFIED, "reached 1 replica(s)")
    }

    /** A sidecar on the release's image serves nobody, so it must not vouch for the container that does. */
    @Test
    fun theServingContainersImageIsComparedAndNoOther() {
        replica("chat-b", image = "engine:v0", sidecar = "engine:v1")
        assertKeptOut(follow(), RolloutState.ROLLOUT_STATE_SERVED_MISMATCH, "chat-b: its Pod runs image engine:v0")
    }

    @Test
    fun anAnswerTooLongToBeTheGatewaysIsNotRead() {
        answer = { it["name"] = "x".repeat(1 shl 20) }
        assertKeptOut(follow(), RolloutState.ROLLOUT_STATE_UNVERIFIED, "too long")
    }

    @Test
    fun aReplicaOnAnotherImageIsAMismatch() {
        replica("chat-b", image = "engine:v0")
        assertKeptOut(follow(), RolloutState.ROLLOUT_STATE_SERVED_MISMATCH, "chat-b: its Pod runs image engine:v0, not engine:v1")
    }

    /** A check that could not run is neither READY nor a mismatch, whatever stopped it. */
    @Test
    fun aCheckThatCouldNotRunIsUnverified() {
        fun unverified(reason: String) = assertKeptOut(follow(), RolloutState.ROLLOUT_STATE_UNVERIFIED, reason)

        for ((code, words) in mapOf(401 to "does not know the tenant_api_key", 404 to "no deployment", 429 to "rate limit", 503 to "could not check")) {
            status = code
            unverified(words)
        }
        status = 200

        answer = { it["uncovered"] = listOf("1 endpoint(s) of its Service name no Pod that can be asked") }
        unverified("could not ask everything a request can reach: 1 endpoint(s) of its Service name no Pod")
        answer = { it["replicas"] = emptyList<Any>() }
        unverified("reached 0 replica(s)")
        answer = { it["generation"] = 1000 }
        unverified("does not route by generation")
        answer = { it["uid"] = "another" }
        unverified("does not route by generation")
        // Another tenant's key reaches a deployment of the same name in that tenant's namespace.
        answer = { it["namespace"] = "serving-b" }
        unverified("does not reach this deployment")
        answer = {}

        replicas["chat-b"]!!.putAll(mapOf("answered" to false, "reason" to "no_answer", "artifact" to ""))
        unverified("chat-b: the engine did not say what it serves (no_answer)")
        replica("chat-b")
        replicas["chat-b"]!!["podUID"] = "an-earlier-pod"
        unverified("chat-b: its Pod is gone or was replaced")
        replicas.remove("chat-b")
        unverified("the controller counts 2 ready")

        gateway.stop(0)
        unverified("the gateway did not answer")
    }

    /** Every replica serves the release, and no request reaches one, because the endpoint picker is not there. */
    @Test
    fun aDeploymentWhoseRequestsTheGatewayRefusesIsNotReady() {
        val refusal = "endpoint_picker_unavailable: the endpoint picker chat-epp has no ready Pod"
        answer = { it["refusal"] = refusal }
        val e = follow()
        assertKeptOut(e, RolloutState.ROLLOUT_STATE_UNVERIFIED, "the gateway refuses requests to this deployment ($refusal)")
        assertThat(e.last.served.replicasList.map { it.matches }).containsExactly(true, true)

        replica("chat-b", artifact = OLD)
        val old = follow()
        assertKeptOut(old, RolloutState.ROLLOUT_STATE_SERVED_MISMATCH, "chat-b: the engine serves $OLD")
        assertThat(old.last.served.reason).contains(refusal)

        replica("chat-b")
        onAsk = { answer = {} }
        assertThat(follow().states.last()).isEqualTo(RolloutState.ROLLOUT_STATE_READY)
    }

    /** Whatever the answer says beside what is read, or leaves out, is not passed over. */
    @Test
    fun anAnswerThatIsNotReadWholeIsUnverified() {
        fun unverified(reason: String) = assertKeptOut(follow(), RolloutState.ROLLOUT_STATE_UNVERIFIED, reason)
        raw = { it + it }
        unverified("could not be read")
        raw = { it.replaceFirst("\"uncovered\":[]", "\"uncovered\":[\"x\"],\"uncovered\":[]") }
        unverified("could not be read")
        raw = { it }
        answer = { it["warning"] = "x" }
        unverified("another version")
        answer = { it.remove("refusal") }
        unverified("another version")
        answer = {}
        replicas["chat-b"]!!["stale"] = true
        unverified("another version")
        replica("chat-b")
        replicas["chat-b"]!!.remove("draining")
        unverified("another version")
        replica("chat-b")
        replicas["chat-b"]!!["model"] = "other"
        unverified("names two models")
    }

    /** A value of another type is no answer, and must not read as an engine that said nothing. */
    @Test
    fun aValueOfTheWrongTypeIsUnverified() {
        val wrong = listOf(null, 1, true, "x", listOf("x"), mapOf("a" to "b"))
        fun refused(field: String, body: MutableMap<String, Any?>, right: (Any?) -> Boolean) {
            for (v in wrong.filterNot(right)) {
                val text = ObjectMapper().writeValueAsString(body + (field to v))
                raw = { text }
                assertThatThrownBy { GatewayServedModels("http://127.0.0.1:${gateway.address.port}").ask(TenantApiKey.of(key), "chat") }
                    .describedAs("$field = $v").hasMessageContaining("wrong type")
            }
        }
        val replica = replicas["chat-a"]!!
        val body = mutableMapOf<String, Any?>(
            "namespace" to "serving-a", "name" to "chat", "uid" to "u", "generation" to 1, "model" to "chat", "uncovered" to emptyList<String>(),
            "refusal" to "", "replicas" to listOf(replica),
        )
        for (f in listOf("namespace", "name", "uid", "model", "refusal")) refused(f, body) { it is String }
        refused("generation", body) { it is Int }
        // The wrong list among the values above holds text, which is right here.
        refused("uncovered", body) { it is List<*> }
        for (v in listOf(null, 1, "")) {
            raw = { ObjectMapper().writeValueAsString(body + ("uncovered" to listOf(v))) }
            assertThatThrownBy { GatewayServedModels("http://127.0.0.1:${gateway.address.port}").ask(TenantApiKey.of(key), "chat") }
                .describedAs("uncovered holds $v").hasMessageContaining("wrong type")
        }
        refused("replicas", body) { it is List<*> }
        for (f in listOf("pod", "podUID", "reason", "model", "artifact", "revision", "draining", "answered")) {
            for (v in wrong.filterNot { if (f == "draining" || f == "answered") it is Boolean else it is String }) {
                val text = ObjectMapper().writeValueAsString(body + ("replicas" to listOf(replica + (f to v))))
                raw = { text }
                assertThatThrownBy { GatewayServedModels("http://127.0.0.1:${gateway.address.port}").ask(TenantApiKey.of(key), "chat") }
                    .describedAs("replica $f = $v").hasMessageContaining("wrong type")
            }
        }
        raw = { it.replace("\"revision\":\"\"", "\"revision\":{\"is\":\"old\"}") }
        assertKeptOut(follow(), RolloutState.ROLLOUT_STATE_UNVERIFIED, "wrong type")
    }

    /** One Pod answers at two addresses, and both are held to the release and count as one replica. */
    @Test
    fun aPodAskedTwiceIsOneReplicaAndBothAnswersCount() {
        replicas["chat-a again"] = LinkedHashMap(replicas["chat-a"]!!)
        replicas.remove("chat-b")
        assertKeptOut(follow(), RolloutState.ROLLOUT_STATE_UNVERIFIED, "reached 1 replica(s)")
        replica("chat-b")
        assertThat(follow().states).containsExactly(RolloutState.ROLLOUT_STATE_READY)
        replicas["chat-a again"]!!["draining"] = true
        assertKeptOut(follow(), RolloutState.ROLLOUT_STATE_UNVERIFIED, "reached 1 replica(s)")
        replicas["chat-a again"]!!["draining"] = false
        replicas["chat-a again"]!!["artifact"] = OLD
        assertKeptOut(follow(), RolloutState.ROLLOUT_STATE_SERVED_MISMATCH, "chat-a: the engine serves $OLD")
    }

    @Test
    fun aPodWithTwoServingContainersIsUnverified() {
        replica("chat-b", sidecar = "engine:v1", sidecarName = "kserve-container")
        assertKeptOut(follow(), RolloutState.ROLLOUT_STATE_UNVERIFIED, "chat-b: its Pod has not exactly one container that serves")
    }

    /** A replica that is known to be wrong is reported as wrong although another could not be asked. */
    @Test
    fun aMismatchIsNotHiddenByAReplicaThatCouldNotBeAsked() {
        replicas["chat-a"]!!.putAll(mapOf("answered" to false, "reason" to "no_answer", "artifact" to ""))
        replica("chat-b", artifact = OLD)
        assertKeptOut(follow(), RolloutState.ROLLOUT_STATE_SERVED_MISMATCH, "chat-b: the engine serves")
        replicas.remove("chat-a")
        assertKeptOut(follow(), RolloutState.ROLLOUT_STATE_SERVED_MISMATCH, "chat-b: the engine serves")
    }

    /** Neither can change while the stream lasts, so the stream says so and ends instead of running to its cap. */
    @Test
    fun aCheckThatCanNeverRunEndsTheStreamUnverified() {
        val noKey = follow(tenantKey = "")
        assertThat(noKey.states).containsExactly(RolloutState.ROLLOUT_STATE_UNVERIFIED)
        assertThat(noKey.last.served.reason).contains("no tenant_api_key")
        assertThat(noKey.status.code).isEqualTo(Status.Code.OK)

        server.close()
        serve("")
        val noGateway = follow()
        assertThat(noGateway.states).containsExactly(RolloutState.ROLLOUT_STATE_UNVERIFIED)
        assertThat(noGateway.last.served.reason).contains("no gateway is configured")
        assertThat(asked).isEmpty()
    }

    @Test
    fun aKeyThatIsNoKeyIsRefusedWithoutBeingRepeated() {
        val e = follow(tenantKey = "secret\nX-Other: 1")
        assertThat(e.status.code).isEqualTo(Status.Code.INVALID_ARGUMENT)
        assertThat(e.status.description).doesNotContain("secret")
        assertThat(asked).isEmpty()
    }

    /** The replicas answered for an object that has moved on, so their answer says nothing about it. */
    @Test
    fun aReplicaCountThatChangesDuringTheCheckIsNotReady() {
        onAsk = { n -> if (n == 1) ready(3) }
        val e = follow()
        assertThat(e.states).doesNotContain(RolloutState.ROLLOUT_STATE_READY)
        assertThat(e.messages.first().served.reason).contains("changed while it was being checked")
    }

    @Test
    fun aNewerGenerationDuringTheCheckEndsTheStreamAborted() {
        onAsk = { n -> if (n == 1) cluster.editSpec { it["image"] = "engine:v2" } }
        val e = follow()
        assertThat(e.states).doesNotContain(RolloutState.ROLLOUT_STATE_READY)
        assertThat(e.status.code).isEqualTo(Status.Code.ABORTED)
    }

    /** A gateway that hangs costs one check, and the stream asks again. */
    @Test
    fun aCheckThatRunsOverOneCallsLimitIsUnverifiedAndAskedAgain() {
        server.close()
        serve("http://127.0.0.1:${gateway.address.port}", streamFor = Duration.ofSeconds(8), callFor = Duration.ofMillis(700))
        onAsk = { n -> if (n == 1) Thread.sleep(1_500) }
        val e = follow()
        assertThat(e.states).containsExactly(RolloutState.ROLLOUT_STATE_UNVERIFIED, RolloutState.ROLLOUT_STATE_READY)
        assertThat(e.messages.first().served.reason).contains("longer than one call")
    }

    /** The key is the caller's secret, so neither an answer nor a log line repeats it, on the failing paths either. */
    @Test
    @ExtendWith(OutputCaptureExtension::class)
    fun noAnswerAndNoLogLineCarriesTheKey(output: CapturedOutput) {
        val ends = arrayListOf(follow())
        status = 401
        ends += follow()
        gateway.stop(0)
        ends += follow()
        assertThat(output.all).contains("the gateway did not answer a served revision check").doesNotContain(key)
        for (e in ends) {
            assertThat(e.messages.toString() + e.status).doesNotContain(key)
        }
    }

    /** The one object that carries the key prints none, so an exception or a log line that names it shows none either. */
    @Test
    @ExtendWith(OutputCaptureExtension::class)
    fun anExceptionThatNamesTheKeyDoesNotShowIt(output: CapturedOutput) {
        val broken = object : ServedRevisionUseCase {
            override fun check(caller: Caller?, namespace: String, name: String, at: Domain, tenantApiKey: TenantApiKey) =
                throw IllegalStateException("could not check with $tenantApiKey")
        }
        server.close()
        val releases = ModelReleaseService(
            KubernetesInferenceDeployments(client), KubernetesTenantNamespaces(client), journal, TestAccess.byRole(),
        )
        val service = ModelReleaseGrpcService(
            releases, broken, journal, ClusterCalls(Duration.ofSeconds(1)), Duration.ofSeconds(1), Duration.ofMillis(20), Duration.ofMillis(20),
        )
        server = InProcessGrpc(GrpcServices(listOf(service), production.auth))
        stub = ModelReleaseServiceCoroutineStub(server.channel)
        assertThat(follow().status.code).isEqualTo(Status.Code.INTERNAL)
        assertThat(output.all).contains("could not check with a tenant key").doesNotContain(key)
    }

    @Test
    @ExtendWith(OutputCaptureExtension::class)
    fun aPlaintextGatewayUrlIsWarnedAboutAtStart(output: CapturedOutput) {
        GrpcServerConfig().servedModels(GrpcProperties(releaseGatewayUrl = "https://gateway"))
        assertThat(output.all).doesNotContain("in plaintext")
        GrpcServerConfig().servedModels(GrpcProperties(releaseGatewayUrl = "http://gateway"))
        assertThat(output.all).contains("tenant keys go to the gateway in plaintext")
    }

    @Test
    fun aGatewayUrlThatIsMoreThanABaseUrlIsRefusedAtStart() {
        for (bad in listOf("gateway:8080", "http://user:pw@gateway", "http://gateway/path", "http://gateway?x=1", "ftp://gateway")) {
            assertThatThrownBy { GrpcProperties(releaseGatewayUrl = bad) }.isInstanceOf(IllegalArgumentException::class.java)
        }
        GrpcProperties(releaseGatewayUrl = "http://gateway.system.svc:8080/")
    }
}
