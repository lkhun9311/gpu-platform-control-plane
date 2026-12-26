package io.github.lkhun9311.gpuaas.controlapi.release.grpc

import io.fabric8.kubernetes.api.model.GenericKubernetesResource
import io.fabric8.kubernetes.api.model.NamespaceBuilder
import io.fabric8.kubernetes.api.model.NamespaceStatusBuilder
import io.fabric8.kubernetes.api.model.ObjectMetaBuilder
import io.fabric8.kubernetes.client.KubernetesClient
import io.fabric8.kubernetes.client.server.mock.EnableKubernetesMockClient
import io.fabric8.kubernetes.client.server.mock.KubernetesMockServer
import io.github.lkhun9311.gpuaas.controlapi.PostgresTest
import io.github.lkhun9311.gpuaas.controlapi.config.Role
import io.github.lkhun9311.gpuaas.controlapi.grpc.ClusterCalls
import io.github.lkhun9311.gpuaas.controlapi.grpc.DomainCalls
import io.github.lkhun9311.gpuaas.controlapi.grpc.GrpcProperties
import io.github.lkhun9311.gpuaas.controlapi.grpc.GrpcServerConfig
import io.github.lkhun9311.gpuaas.controlapi.grpc.GrpcServices
import io.github.lkhun9311.gpuaas.controlapi.grpc.InProcessGrpc
import io.github.lkhun9311.gpuaas.controlapi.grpc.assertCode
import io.github.lkhun9311.gpuaas.controlapi.grpc.signedIn
import io.github.lkhun9311.gpuaas.controlapi.grpc.statusOf
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.ModelReleaseServiceGrpcKt.ModelReleaseServiceCoroutineStub
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.Release
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.RolloutState
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.RolloutStatus
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.createReleaseRequest
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.deploymentRef
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.releaseSpec
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.rollbackReleaseRequest
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.streamRolloutRequest
import io.github.lkhun9311.gpuaas.controlapi.key.grpc.KeyGrpcService
import io.github.lkhun9311.gpuaas.controlapi.key.port.ResolveKeyUseCase
import io.github.lkhun9311.gpuaas.controlapi.release.ClusterUnavailableException
import io.github.lkhun9311.gpuaas.controlapi.release.ModelRelease
import io.github.lkhun9311.gpuaas.controlapi.release.ModelReleaseService
import io.github.lkhun9311.gpuaas.controlapi.release.ReleaseAttempt
import io.github.lkhun9311.gpuaas.controlapi.release.ReleaseDeniedException
import io.github.lkhun9311.gpuaas.controlapi.release.ReleaseIntent
import io.github.lkhun9311.gpuaas.controlapi.release.kubernetes.GPU_QUOTA_POLICIES
import io.github.lkhun9311.gpuaas.controlapi.release.kubernetes.INFERENCE_DEPLOYMENTS
import io.github.lkhun9311.gpuaas.controlapi.release.kubernetes.KubernetesInferenceDeployments
import io.github.lkhun9311.gpuaas.controlapi.release.kubernetes.KubernetesTenantNamespaces
import io.github.lkhun9311.gpuaas.controlapi.release.kubernetes.PREVIOUS_RELEASE_ANNOTATION
import io.github.lkhun9311.gpuaas.controlapi.release.kubernetes.RELEASE_ANNOTATION
import io.github.lkhun9311.gpuaas.controlapi.release.port.ModelReleaseUseCase
import io.github.lkhun9311.gpuaas.controlapi.release.port.ReleaseJournal
import io.github.lkhun9311.gpuaas.controlapi.release.port.TenantNamespaces
import io.github.lkhun9311.gpuaas.controlapi.security.Access
import io.github.lkhun9311.gpuaas.controlapi.security.Caller
import io.github.lkhun9311.gpuaas.controlapi.security.TestAccess
import io.github.lkhun9311.gpuaas.controlapi.usage.port.TenantUsageQuery
import io.grpc.Metadata
import io.grpc.Status
import io.grpc.StatusException
import java.time.Duration
import java.util.Optional
import java.util.concurrent.CountDownLatch
import java.util.concurrent.TimeUnit
import kotlinx.coroutines.async
import kotlinx.coroutines.channels.Channel
import kotlinx.coroutines.runBlocking
import kotlinx.coroutines.withTimeout
import org.assertj.core.api.Assertions.assertThat
import org.assertj.core.api.Assertions.assertThatThrownBy
import org.junit.jupiter.api.AfterEach
import org.junit.jupiter.api.BeforeEach
import org.junit.jupiter.api.Test
import org.springframework.beans.factory.annotation.Autowired

// The label the tenant bundle puts on a tenant's namespace, written out here so a rename in the code fails this test.
private const val TENANT_LABEL = "platform.lkhun9311.github.io/tenant"

// The label that hands an object's releases to this API, written out here for the same reason.
internal const val OWNER_LABEL = "platform.lkhun9311.github.io/release-owner"

/**
 * ModelReleaseService over an in-process server, with the production interceptor, against a fabric8 CRUD apiserver.
 *
 * The apiserver keeps state and enforces resourceVersion, but runs no controller, so [report] plays the controller's
 * part by writing the status it would write; the kind rehearsal (hack/model-release/grpc-rehearse-kind.sh) is where the
 * real controller answers.
 *
 * Mutations that turn this red (recorded in docs/superpowers/specs/2026-12-16-grpc-model-release-design.md): drop the
 * namespace comparison from ModelReleaseService.authorize, or write the current release instead of the kept one in
 * ModelReleaseService.rollback.
 */
@EnableKubernetesMockClient(crud = true)
class ModelReleaseGrpcTest : PostgresTest() {

    @Autowired lateinit var production: GrpcServices

    @Autowired lateinit var journal: ReleaseJournal

    lateinit var client: KubernetesClient

    lateinit var mockServer: KubernetesMockServer

    private lateinit var gate: StatusGate

    private lateinit var server: InProcessGrpc
    private lateinit var stub: ModelReleaseServiceCoroutineStub

    @BeforeEach
    fun start() {
        tenantNamespace("serving-a", "team-a")
        tenantNamespace("serving-b", "team-b")
        policy("team-a", "serving-a")
        policy("team-b", "serving-b")
        deployment("serving-a", "chat")
        deployment("serving-b", "chat")
        val releases = ModelReleaseService(KubernetesInferenceDeployments(client), KubernetesTenantNamespaces(client), journal, TestAccess.byRole())
        gate = StatusGate(releases)
        val service = ModelReleaseGrpcService(gate, EveryReplicaServes, journal, ClusterCalls(Duration.ofSeconds(5)), Duration.ofSeconds(20), Duration.ofMillis(20), Duration.ofMillis(20))
        // The interceptor is production's own bean, so authentication is exactly what the real port runs.
        server = InProcessGrpc(GrpcServices(listOf(service), production.auth))
        stub = ModelReleaseServiceCoroutineStub(server.channel)
    }

    @AfterEach
    fun stop() = server.close()

    /**
     * Passes every call through, and can hold the stream's next status read until the test has finished a change that
     * takes several apiserver requests, so the stream never reads the object half way through it.
     */
    private class StatusGate(private val delegate: ModelReleaseUseCase) : ModelReleaseUseCase by delegate {
        @Volatile var arrived: CountDownLatch? = null

        @Volatile var hold: CountDownLatch? = null

        override fun status(caller: Caller?, namespace: String?, name: String?) = run {
            arrived?.countDown()
            hold?.await(10, TimeUnit.SECONDS)
            delegate.status(caller, namespace, name)
        }
    }

    // --- fixtures -----------------------------------------------------------------------------------------------

    /** A namespace as the tenant bundle makes it, labelled with the tenant that owns it. */
    private fun tenantNamespace(name: String, tenant: String?) {
        val meta = ObjectMetaBuilder().withName(name)
        tenant?.let { meta.addToLabels(TENANT_LABEL, it) }
        client.namespaces().resource(NamespaceBuilder().withMetadata(meta.build()).build()).create()
    }

    private fun policy(tenant: String, namespace: String) {
        val p = GenericKubernetesResource()
        p.apiVersion = "platform.lkhun9311.github.io/v1"
        p.kind = "GPUQuotaPolicy"
        p.metadata = ObjectMetaBuilder().withName(tenant).build()
        p.additionalProperties["spec"] = mutableMapOf<String, Any?>("tenant" to tenant, "targetNamespace" to namespace)
        client.genericKubernetesResources(GPU_QUOTA_POLICIES).resource(p).create()
    }

    /**
     * A deployment serving r1, recorded as r1, Ready at its generation, as the controller leaves a settled one.
     *
     * @param previous a rollback target annotation to start with, written as given
     */
    private fun deployment(namespace: String, name: String, previous: String? = null) {
        val d = GenericKubernetesResource()
        d.apiVersion = "platform.lkhun9311.github.io/v1"
        d.kind = "InferenceDeployment"
        d.metadata = ObjectMetaBuilder().withName(name).withNamespace(namespace)
            .addToLabels(OWNER_LABEL, "control-api").build()
        d.additionalProperties["spec"] = mutableMapOf<String, Any?>(
            "model" to mutableMapOf("name" to "chat", "storageUri" to "stub://chat/r1"),
            "image" to "engine:v1",
            "gpuCount" to 0,
            "replicas" to 1,
        )
        val objects = client.genericKubernetesResources(INFERENCE_DEPLOYMENTS).inNamespace(namespace)
        val created = objects.resource(d).create()
        // The record names the UID and generation the apiserver gave this object, as a release call writes them.
        // An annotation change leaves the generation where it is, so the one read here is the one the record is read at.
        val uid = created.metadata.uid
        val generation = created.metadata.generation
        created.metadata.annotations = mutableMapOf(
            RELEASE_ANNOTATION to (
                """{"id":"r1","storageUri":"stub://chat/r1","image":"engine:v1","modelRevision":"","modelName":"chat",""" +
                    """"uid":"$uid","generation":$generation}"""
                ),
        )
        previous?.let { created.metadata.annotations[PREVIOUS_RELEASE_ANNOTATION] = it }
        objects.resource(created).update()
        report(namespace, name, "Ready", 1, "True", "MinimumReplicasAvailable")
    }

    private fun delete(namespace: String = "serving-a", name: String = "chat") {
        client.genericKubernetesResources(INFERENCE_DEPLOYMENTS).inNamespace(namespace).withName(name).delete()
    }

    /** Has the platform download the model, as the deployment's owner sets it before handing the releases over. */
    @Suppress("UNCHECKED_CAST")
    private fun pinModel() {
        editSpec { (it["model"] as MutableMap<String, Any?>)["manifestSHA256"] = "a".repeat(64) }
        report("serving-a", "chat", "Ready", 1, "True", "MinimumReplicasAvailable")
    }

    @Suppress("UNCHECKED_CAST")
    private fun digest() = ((obj().additionalProperties["spec"] as Map<String, Any?>)["model"] as Map<String, Any?>)["manifestSHA256"]

    /** Edits the spec as a writer outside this API would. */
    @Suppress("UNCHECKED_CAST")
    private fun editSpec(namespace: String = "serving-a", name: String = "chat", edit: (MutableMap<String, Any?>) -> Unit) {
        val o = obj(namespace, name)
        edit(o.additionalProperties["spec"] as MutableMap<String, Any?>)
        client.genericKubernetesResources(INFERENCE_DEPLOYMENTS).inNamespace(namespace).resource(o).update()
    }

    private fun obj(namespace: String = "serving-a", name: String = "chat"): GenericKubernetesResource =
        client.genericKubernetesResources(INFERENCE_DEPLOYMENTS).inNamespace(namespace).withName(name).get()

    @Suppress("UNCHECKED_CAST")
    private fun storageUri(o: GenericKubernetesResource) =
        ((o.additionalProperties["spec"] as Map<String, Any?>)["model"] as Map<String, Any?>)["storageUri"]

    /** Writes the status the controller writes, at the object's current generation. */
    private fun report(
        namespace: String,
        name: String,
        phase: String,
        ready: Int,
        available: String,
        reason: String,
        observed: Long? = null,
    ) {
        val o = obj(namespace, name)
        val gen = observed ?: o.metadata.generation ?: 1L
        o.additionalProperties["status"] = mutableMapOf<String, Any?>(
            "phase" to phase,
            "observedGeneration" to gen,
            "readyReplicas" to ready,
            "conditions" to listOf(
                mapOf(
                    "type" to "Available", "status" to available, "reason" to reason,
                    "message" to "set by the test", "observedGeneration" to gen,
                    "lastTransitionTime" to "2026-12-16T00:00:00Z",
                ),
            ),
        )
        client.genericKubernetesResources(INFERENCE_DEPLOYMENTS).inNamespace(namespace).resource(o).update()
    }

    private fun ref(namespace: String = "serving-a", name: String = "chat") = deploymentRef {
        this.namespace = namespace
        this.name = name
    }

    private fun create(user: String, storage: String, id: String, namespace: String = "serving-a", name: String = "chat"): Release =
        runBlocking {
            stub.createRelease(
                createReleaseRequest {
                    deployment = ref(namespace, name)
                    release = releaseSpec {
                        releaseId = id
                        storageUri = storage
                    }
                },
                signedIn(user),
            )
        }

    private fun rollback(user: String, namespace: String = "serving-a", name: String = "chat"): Release =
        runBlocking { stub.rollbackRelease(rollbackReleaseRequest { deployment = ref(namespace, name) }, signedIn(user)) }

    private fun streamFirst(user: String, namespace: String = "serving-a", generation: Long = 0): RolloutStatus =
        runBlocking {
            var first: RolloutStatus? = null
            try {
                stub.streamRollout(
                    streamRolloutRequest {
                        deployment = ref(namespace)
                        this.generation = generation
                    },
                    signedIn(user),
                ).collect {
                    first = it
                    throw StopCollecting()
                }
            } catch (e: StopCollecting) {
                // The first message is all this helper reads.
            }
            first ?: error("the stream ended without a message")
        }

    private class StopCollecting : RuntimeException()

    // --- create --------------------------------------------------------------------------------------------------

    @Test
    fun theProductionServerCarriesTheReleaseService() {
        assertThat(production.services).anyMatch { it is ModelReleaseGrpcService }
    }

    /**
     * The release RPCs are off unless a deployment turns them on.
     * They need RBAC on InferenceDeployments, GPUQuotaPolicies and namespaces that a deployment serving only keys and
     * usage does not grant, and there every release call would fail as a Kubernetes 403.
     */
    @Test
    fun theReleaseServiceIsOffUnlessEnabled(
        @Autowired resolving: ResolveKeyUseCase,
        @Autowired usage: TenantUsageQuery,
        @Autowired releases: ModelReleaseUseCase,
        @Autowired access: Access,
        @Autowired calls: DomainCalls,
    ) {
        val services = GrpcServerConfig().grpcServices(resolving, usage, releases, EveryReplicaServes, journal, access, production.auth, calls, GrpcProperties())
        assertThat(services.services).noneMatch { it is ModelReleaseGrpcService }
        assertThat(services.services).anyMatch { it is KeyGrpcService }
    }

    @Test
    fun aTenantAdminReleasesInItsOwnNamespaceAndTheSpecAndRecordChangeTogether() {
        val before = obj().metadata.generation!!

        val r = create("alice", "stub://chat/r2", "r2")

        val after = obj()
        assertThat(after.metadata.generation).isGreaterThan(before)
        assertThat(r.generation).isEqualTo(after.metadata.generation)
        assertThat(storageUri(after)).isEqualTo("stub://chat/r2")
        assertThat(r.current.releaseId).isEqualTo("r2")
        assertThat(r.current.storageUri).isEqualTo("stub://chat/r2")
        // An empty image in the request keeps the deployment's own.
        assertThat(r.current.image).isEqualTo("engine:v1")
        assertThat(r.previous.releaseId).isEqualTo("r1")
        assertThat(r.previous.storageUri).isEqualTo("stub://chat/r1")
        assertThat(after.metadata.annotations[RELEASE_ANNOTATION]).contains("\"id\":\"r2\"")
        assertThat(after.metadata.annotations[PREVIOUS_RELEASE_ANNOTATION]).contains("stub://chat/r1")
    }

    @Test
    fun aReleaseOnAnUnfinishedRolloutIsRefusedAndAnUnchangedOneAlreadyExists() {
        create("alice", "stub://chat/r2", "r2")
        // The controller has not reported on the new generation yet.
        assertCode(statusOf { create("alice", "stub://chat/r3", "r3") }, Status.Code.FAILED_PRECONDITION)
        report("serving-a", "chat", "Ready", 1, "True", "MinimumReplicasAvailable")
        assertCode(statusOf { create("alice", "stub://chat/r2", "r2-again") }, Status.Code.ALREADY_EXISTS)
        assertCode(statusOf { create("alice", "", "empty") }, Status.Code.INVALID_ARGUMENT)
        assertCode(statusOf { create("alice", "stub://chat/r9", "r9", name = "absent") }, Status.Code.NOT_FOUND)
    }

    // --- stream --------------------------------------------------------------------------------------------------

    /**
     * Follows a release from the controller not yet having seen it, through Progressing, to Ready, and the stream
     * then ends by itself.
     * Each status is written only after the previous message arrived, so the sequence does not depend on timing.
     */
    @Test
    fun theStreamFollowsTheReleaseToReadyAndEnds(): Unit = runBlocking {
        val r = create("alice", "stub://chat/r2", "r2")
        val got = Channel<RolloutStatus>(Channel.UNLIMITED)
        val done = async {
            stub.streamRollout(
                streamRolloutRequest {
                    deployment = ref()
                    generation = r.generation
                },
                signedIn("victor"),
            ).collect { got.send(it) }
        }
        withTimeout(10_000) {
            val first = got.receive()
            assertThat(first.state).isEqualTo(RolloutState.ROLLOUT_STATE_NOT_OBSERVED)
            assertThat(first.targetGeneration).isEqualTo(r.generation)

            report("serving-a", "chat", "Progressing", 0, "False", "RolloutInProgress")
            val second = got.receive()
            assertThat(second.state).isEqualTo(RolloutState.ROLLOUT_STATE_PROGRESSING)
            assertThat(second.observedGeneration).isEqualTo(r.generation)
            assertThat(second.available.reason).isEqualTo("RolloutInProgress")

            report("serving-a", "chat", "Ready", 1, "True", "MinimumReplicasAvailable")
            val third = got.receive()
            assertThat(third.state).isEqualTo(RolloutState.ROLLOUT_STATE_READY)
            // The condition is the controller's, copied as it stands on the object.
            assertThat(third.available.status).isEqualTo("True")
            assertThat(third.available.reason).isEqualTo("MinimumReplicasAvailable")
            assertThat(third.available.observedGeneration).isEqualTo(r.generation)
            assertThat(third.readyReplicas).isEqualTo(1)

            done.await()
        }
        got.close()
        assertThat(got.tryReceive().getOrNull()).isNull()
    }

    @Test
    fun aDegradedRolloutEndsTheStreamFailed(): Unit = runBlocking {
        val r = create("alice", "stub://chat/r2", "r2")
        report("serving-a", "chat", "Degraded", 0, "False", "ProgressDeadlineExceeded")
        val all = withTimeout(10_000) {
            val seen = ArrayList<RolloutStatus>()
            stub.streamRollout(streamRolloutRequest {
                deployment = ref()
                generation = r.generation
            }, signedIn("alice")).collect { seen += it }
            seen
        }
        assertThat(all.map { it.state }).containsExactly(RolloutState.ROLLOUT_STATE_FAILED)
        assertThat(all.last().available.reason).isEqualTo("ProgressDeadlineExceeded")
    }

    @Test
    fun aNewerGenerationEndsTheStreamAborted() {
        val r = create("alice", "stub://chat/r2", "r2")
        rollback("alice")
        val status = statusOf {
            runBlocking {
                stub.streamRollout(streamRolloutRequest {
                    deployment = ref()
                    generation = r.generation
                }, signedIn("alice")).collect { }
            }
        }
        assertCode(status, Status.Code.ABORTED)
    }

    // --- rollback ------------------------------------------------------------------------------------------------

    @Test
    fun aRollbackWritesTheKeptReleaseBackAndKeepsNothing() {
        val released = create("alice", "stub://chat/r2", "r2")
        report("serving-a", "chat", "Ready", 1, "True", "MinimumReplicasAvailable")

        val back = rollback("alice")

        val after = obj()
        assertThat(storageUri(after)).isEqualTo("stub://chat/r1")
        assertThat(back.current.releaseId).isEqualTo("r1")
        assertThat(back.current.storageUri).isEqualTo("stub://chat/r1")
        assertThat(back.generation).isEqualTo(after.metadata.generation).isGreaterThan(released.generation)
        assertThat(back.hasPrevious()).isFalse()
        assertThat(after.metadata.annotations).doesNotContainKey(PREVIOUS_RELEASE_ANNOTATION)
        assertThat(after.metadata.annotations[RELEASE_ANNOTATION]).contains("\"id\":\"r1\"")
        // The history is one deep, so a second rollback has nothing to return to.
        assertCode(statusOf { rollback("alice") }, Status.Code.FAILED_PRECONDITION)
    }

    /** A rollback is what a release that never becomes Ready needs, so it is not held to the Ready precondition. */
    @Test
    fun aRollbackIsAllowedWhileTheReleaseIsFailing() {
        create("alice", "stub://chat/r2", "r2")
        report("serving-a", "chat", "Degraded", 0, "False", "ProgressDeadlineExceeded")
        assertThat(rollback("alice").current.storageUri).isEqualTo("stub://chat/r1")
    }

    @Test
    fun aDeploymentWithNoKeptReleaseHasNothingToRollBackTo() {
        assertCode(statusOf { rollback("alice") }, Status.Code.FAILED_PRECONDITION)
    }

    // --- review findings ---------------------------------------------------------------------------------------

    /**
     * A name or namespace that is not a Kubernetes name is refused before any lookup.
     * Fabric8 puts both into the request path, so path or query syntax in them could address another object than the
     * one the namespace check approved.
     */
    @Test
    fun aReferenceThatIsNotAKubernetesNameIsInvalid() {
        val before = obj().metadata.resourceVersion
        for (bad in listOf("chat/status", "../serving-b/chat", "chat?dryRun=All", "Chat", "chat.v1", "-chat")) {
            assertCode(statusOf { create("alice", "stub://chat/r2", "r2", name = bad) }, Status.Code.INVALID_ARGUMENT)
            assertCode(statusOf { rollback("alice", name = bad) }, Status.Code.INVALID_ARGUMENT)
        }
        for (bad in listOf("serving-a/x", "Serving-A", "serving-a?x=1")) {
            assertCode(statusOf { create("root", "stub://chat/r2", "r2", namespace = bad) }, Status.Code.INVALID_ARGUMENT)
        }
        assertThat(obj().metadata.resourceVersion).isEqualTo(before)
    }

    /**
     * A namespace another tenant's policy also targets is not this tenant's to write, even when the routing rule picks
     * it for this tenant, because a release there replaces what the other tenant is served.
     * Reading it stays allowed, since the gateway routes this tenant to those deployments.
     */
    @Test
    fun aTenantCannotWriteInANamespaceAnotherTenantAlsoTargets() {
        policy("team-c", "serving-a")
        assertCode(statusOf { create("alice", "stub://chat/r2", "r2") }, Status.Code.PERMISSION_DENIED)
        assertCode(statusOf { rollback("alice") }, Status.Code.PERMISSION_DENIED)
        assertThat(storageUri(obj())).isEqualTo("stub://chat/r1")
        assertThat(streamFirst("victor").state).isEqualTo(RolloutState.ROLLOUT_STATE_READY)
        // An admin still may, because it acts for the platform and not for one tenant.
        assertThat(create("root", "stub://chat/r2", "r2").current.releaseId).isEqualTo("r2")
    }

    /**
     * The digest pins the files of the address beside it.
     * Another address under the old digest would stop the engine that serves and never start the next.
     * Mutation that turns this red: skip requireAddressKeptUnderDigest in ModelReleaseService.write.
     */
    @Test
    fun aReleaseOfAnotherAddressIsRefusedWhileADigestPinsTheModel() {
        pinModel()
        val before = obj().metadata.resourceVersion

        val refused = statusOf { create("alice", "stub://chat/r2", "r2") }

        assertCode(refused, Status.Code.FAILED_PRECONDITION)
        assertThat(refused.description).contains("spec.model.manifestSHA256")
        assertThat(obj().metadata.resourceVersion).isEqualTo(before)
        assertThat(storageUri(obj())).isEqualTo("stub://chat/r1")
        // The digest was set after the kept release, and a rollback may not put another address under it either.
        assertCode(statusOf { rollback("alice") }, Status.Code.FAILED_PRECONDITION)
        assertThat(obj().metadata.resourceVersion).isEqualTo(before)
    }

    /** The files stay the ones the digest names, so only the engine that loads them changes, there and back. */
    @Test
    fun aReleaseOfAnotherImageKeepsTheDigestOfAPinnedModel() {
        pinModel()

        val r = runBlocking {
            stub.createRelease(
                createReleaseRequest {
                    deployment = ref()
                    release = releaseSpec {
                        releaseId = "r2"
                        storageUri = "stub://chat/r1"
                        image = "engine:v2"
                    }
                },
                signedIn("alice"),
            )
        }

        assertThat(r.current.image).isEqualTo("engine:v2")
        assertThat(digest()).isEqualTo("a".repeat(64))
        assertThat(rollback("alice").current.image).isEqualTo("engine:v1")
        assertThat(digest()).isEqualTo("a".repeat(64))
    }

    /**
     * An admin's release is written in a namespace that is no tenant's as well.
     * This is why config/policy/release-owned-fields.yaml holds the release fields in every namespace.
     */
    @Test
    fun anAdminReleasesInANamespaceThatIsNoTenants() {
        tenantNamespace("shared", null)
        deployment("shared", "chat")
        assertThat(create("root", "stub://chat/r2", "r2", namespace = "shared").current.releaseId).isEqualTo("r2")
        assertThat(storageUri(obj("shared"))).isEqualTo("stub://chat/r2")
    }

    /** A stream given the release's UID refuses an object created again under the same name. */
    @Test
    fun aStreamGivenAnotherObjectsUidIsRefused() {
        val r = create("alice", "stub://chat/r2", "r2")
        assertThat(r.uid).isNotEmpty()
        delete()
        deployment("serving-a", "chat")
        val status = statusOf {
            runBlocking {
                stub.streamRollout(
                    streamRolloutRequest {
                        deployment = ref()
                        generation = 1
                        uid = r.uid
                    },
                    signedIn("alice"),
                ).collect { }
            }
        }
        assertCode(status, Status.Code.FAILED_PRECONDITION)
    }

    /**
     * A stream pins the first UID it reads, so an object deleted and created again, and brought to the followed
     * generation, is not reported as the followed release becoming Ready.
     */
    @Test
    fun aStreamDoesNotFollowARecreatedObjectToReady(): Unit = runBlocking {
        val r = create("alice", "stub://chat/r2", "r2")
        val got = Channel<RolloutStatus>(Channel.UNLIMITED)
        val done = async {
            runCatching {
                stub.streamRollout(
                    streamRolloutRequest {
                        deployment = ref()
                        generation = r.generation
                    },
                    signedIn("alice"),
                ).collect { got.send(it) }
            }
        }
        withTimeout(10_000) {
            assertThat(got.receive().state).isEqualTo(RolloutState.ROLLOUT_STATE_NOT_OBSERVED)
            // The stream's next read waits at the gate, so it sees the replacement whole and not the gap where no
            // object exists, which would end the stream NOT_FOUND and never reach the UID check.
            val arrived = CountDownLatch(1)
            val hold = CountDownLatch(1)
            gate.arrived = arrived
            gate.hold = hold
            assertThat(arrived.await(10, TimeUnit.SECONDS)).isTrue()
            delete()
            deployment("serving-a", "chat")
            while (obj().metadata.generation!! < r.generation) {
                editSpec { it["replicas"] = (it["replicas"] as Number).toInt() + 1 }
            }
            report("serving-a", "chat", "Ready", 1, "True", "MinimumReplicasAvailable")
            hold.countDown()
            val outcome = done.await()
            got.close()
            val states = ArrayList<RolloutState>()
            for (m in got) {
                states += m.state
            }
            assertThat(states).doesNotContain(RolloutState.ROLLOUT_STATE_READY)
            val failure = outcome.exceptionOrNull()
            assertThat(failure).isInstanceOf(StatusException::class.java)
            assertCode((failure as StatusException).status, Status.Code.FAILED_PRECONDITION)
        }
    }

    /**
     * A kept release saved without an engine cannot be restored once an engine was added by hand: the engine's revision
     * would stay, and the result would be a combination nobody released.
     * The kept release is not consumed by the refusal.
     */
    @Test
    fun aRollbackThatCannotRestoreTheEngineRevisionIsRefused() {
        create("alice", "stub://chat/r2", "r2")
        report("serving-a", "chat", "Ready", 1, "True", "MinimumReplicasAvailable")
        editSpec {
            it["engine"] = mutableMapOf(
                "vllm" to mutableMapOf("profile" to "v0.27.1-a10g", "modelRevision" to "a".repeat(40)),
            )
        }
        assertCode(statusOf { rollback("alice") }, Status.Code.FAILED_PRECONDITION)
        assertThat(obj().metadata.annotations).containsKey(PREVIOUS_RELEASE_ANNOTATION)
        assertThat(storageUri(obj())).isEqualTo("stub://chat/r2")
    }

    /** A kept release missing a field, or holding one of the wrong type, is no release: rollback has nothing to use. */
    @Test
    fun aMalformedKeptReleaseIsTreatedAsAbsent() {
        val malformed = listOf(
            """{"id":"r0","storageUri":"stub://chat/r0"}""",
            """{"id":"r0","storageUri":"stub://chat/r0","image":"","modelRevision":""}""",
            """{"id":"r0","storageUri":"stub://chat/r0","image":7,"modelRevision":""}""",
            """{"id":"r0","storageUri":"stub://chat/r0","image":"engine:v0"}""",
            """{"storageUri":"stub://chat/r0","image":"engine:v0","modelRevision":""}""",
            """["stub://chat/r0"]""",
            // Two records one after the other: a decoder that stops at the first value would use it.
            """{"id":"r0","storageUri":"stub://chat/r0","image":"engine:v0","modelRevision":""}{"id":"r9"}""",
            // A field given twice: a decoder that keeps the last value would roll back to an address nobody recorded.
            """{"id":"r0","storageUri":"stub://chat/r0","storageUri":"stub://chat/r9","image":"engine:v0","modelRevision":""}""",
        )
        for ((i, m) in malformed.withIndex()) {
            val name = "bad$i"
            deployment("serving-a", name, previous = m)
            assertCode(statusOf { rollback("alice", name = name) }, Status.Code.FAILED_PRECONDITION)
            assertThat(storageUri(obj(name = name))).isEqualTo("stub://chat/r1")
        }
        // The same deployment with a whole record rolls back, so each refusal above is the record's and not the fixture's.
        deployment("serving-a", "whole", previous = """{"id":"r0","storageUri":"stub://chat/r0","image":"engine:v0","modelRevision":""}""")
        assertThat(rollback("alice", name = "whole").current.storageUri).isEqualTo("stub://chat/r0")
    }

    /**
     * Each check reads routing and sole ownership from one list of the policies, and a write checks three times: before
     * the object is read, after it, and after the adapter's last read just before the update.
     * Two lists within one check could disagree when policies change between them, and a write could then pass without
     * any one state of the cluster satisfying both rules.
     */
    @Test
    fun eachCheckReadsThePoliciesOnce() {
        while (mockServer.takeRequest(50, TimeUnit.MILLISECONDS) != null) {
            // Drains the fixtures' requests.
        }
        create("alice", "stub://chat/r2", "r2")
        var lists = 0
        while (true) {
            val req = mockServer.takeRequest(50, TimeUnit.MILLISECONDS) ?: break
            if (req.path.orEmpty().contains("gpuquotapolicies")) {
                lists++
            }
        }
        assertThat(lists).isEqualTo(3)
    }

    /**
     * After a release, a writer outside this API changes what is served; the kept release is the predecessor of the
     * recorded one, not of what now runs, so restoring it would overwrite that change with unrelated history.
     */
    @Test
    fun aRollbackAfterAnOutsideEditIsRefused() {
        create("alice", "stub://chat/r2", "r2")
        @Suppress("UNCHECKED_CAST")
        editSpec { (it["model"] as MutableMap<String, Any?>)["storageUri"] = "stub://chat/r3" }
        assertCode(statusOf { rollback("alice") }, Status.Code.FAILED_PRECONDITION)
        assertThat(storageUri(obj())).isEqualTo("stub://chat/r3")
        assertThat(obj().metadata.annotations).containsKey(PREVIOUS_RELEASE_ANNOTATION)
    }

    /**
     * An outside writer changes the release to r3 and then puts r2 back, so the spec again matches the record by content.
     * r3 was what preceded r2 there, not the kept r1, so restoring r1 would skip over a release nobody made through
     * this API.
     */
    @Test
    fun aRollbackAfterAnOutsideEditAndItsReversalIsRefused() {
        create("alice", "stub://chat/r2", "r2")
        @Suppress("UNCHECKED_CAST")
        editSpec { (it["model"] as MutableMap<String, Any?>)["storageUri"] = "stub://chat/r3" }
        @Suppress("UNCHECKED_CAST")
        editSpec { (it["model"] as MutableMap<String, Any?>)["storageUri"] = "stub://chat/r2" }
        report("serving-a", "chat", "Ready", 1, "True", "MinimumReplicasAvailable")
        assertCode(statusOf { rollback("alice") }, Status.Code.FAILED_PRECONDITION)
        assertThat(storageUri(obj())).isEqualTo("stub://chat/r2")
    }

    /**
     * A deployment whose deletion has begun stays readable while a finalizer holds it, and may still report Ready.
     * A release or rollback written there would be reported as a success that is about to disappear, so both are
     * refused and the spec is left alone.
     */
    @Test
    fun aDeploymentBeingDeletedIsNotReleasedOrRolledBack() {
        create("alice", "stub://chat/r2", "r2")
        report("serving-a", "chat", "Ready", 1, "True", "MinimumReplicasAvailable")
        val objects = client.genericKubernetesResources(INFERENCE_DEPLOYMENTS).inNamespace("serving-a")
        val held = obj()
        held.metadata.finalizers = mutableListOf("example.com/hold")
        objects.resource(held).update()
        delete()
        assertThat(obj().metadata.deletionTimestamp).isNotNull()

        assertCode(statusOf { create("alice", "stub://chat/r3", "r3") }, Status.Code.FAILED_PRECONDITION)
        assertCode(statusOf { rollback("alice") }, Status.Code.FAILED_PRECONDITION)
        assertThat(storageUri(obj())).isEqualTo("stub://chat/r2")
    }

    /**
     * A finalizer keeps a deployment whose deletion has begun readable with its UID, generation and Ready status.
     * Its replicas are on their way out, so the stream must not end on READY for it.
     */
    @Test
    fun aDeploymentBeingDeletedDoesNotStreamReady() {
        create("alice", "stub://chat/r2", "r2")
        report("serving-a", "chat", "Ready", 1, "True", "MinimumReplicasAvailable")
        val objects = client.genericKubernetesResources(INFERENCE_DEPLOYMENTS).inNamespace("serving-a")
        val held = obj()
        held.metadata.finalizers = mutableListOf("example.com/hold")
        objects.resource(held).update()
        delete()
        assertThat(obj().metadata.deletionTimestamp).isNotNull()

        assertCode(statusOf { streamFirst("alice") }, Status.Code.FAILED_PRECONDITION)
    }

    /**
     * A namespace the apiserver reports as Terminating refuses every new Pod, while its InferenceDeployment can still be
     * read and updated until the namespace controller deletes it.
     * A release or rollback there would be reported for a generation that can never roll out, and a Ready read there
     * is about to disappear, so all three are refused and the spec is left alone.
     */
    @Test
    fun aTerminatingNamespaceIsNotReleasedRolledBackOrStreamed() {
        create("alice", "stub://chat/r2", "r2")
        report("serving-a", "chat", "Ready", 1, "True", "MinimumReplicasAvailable")
        val ns = client.namespaces().withName("serving-a").get()
        ns.status = NamespaceStatusBuilder().withPhase("Terminating").build()
        // The mock apiserver has no status subresource for namespaces, so the phase goes in with the object.
        client.namespaces().resource(ns).update()
        assertThat(client.namespaces().withName("serving-a").get().status.phase).isEqualTo("Terminating")

        assertTerminatingRefused()
    }

    /** The same refusal for a namespace whose deletion has begun before its phase was reported. */
    @Test
    fun aNamespaceBeingDeletedIsNotReleasedRolledBackOrStreamed() {
        create("alice", "stub://chat/r2", "r2")
        report("serving-a", "chat", "Ready", 1, "True", "MinimumReplicasAvailable")
        val ns = client.namespaces().withName("serving-a").get()
        ns.metadata.finalizers = mutableListOf("example.com/hold")
        client.namespaces().resource(ns).update()
        client.namespaces().withName("serving-a").delete()
        assertThat(client.namespaces().withName("serving-a").get().metadata.deletionTimestamp).isNotNull()

        assertTerminatingRefused()
    }

    private fun assertTerminatingRefused() {
        assertCode(statusOf { create("alice", "stub://chat/r3", "r3") }, Status.Code.FAILED_PRECONDITION)
        assertCode(statusOf { rollback("alice") }, Status.Code.FAILED_PRECONDITION)
        assertCode(statusOf { streamFirst("alice") }, Status.Code.FAILED_PRECONDITION)
        assertThat(storageUri(obj())).isEqualTo("stub://chat/r2")
    }

    /**
     * A deployment deleted and created again from an exported manifest carries the old object's release annotations.
     * The kept release preceded a release on the old object, not on this one, so restoring it would put back a model
     * this object never served.
     * The caller's own UID and generation for the new object do not make that history its own.
     */
    @Test
    fun aRecreatedDeploymentDoesNotRollBackToInheritedHistory() {
        create("alice", "stub://chat/r2", "r2")
        val exported = obj()
        assertThat(exported.metadata.annotations).containsKey(PREVIOUS_RELEASE_ANNOTATION)
        delete()
        val copy = GenericKubernetesResource()
        copy.apiVersion = exported.apiVersion
        copy.kind = exported.kind
        copy.metadata = ObjectMetaBuilder().withName("chat").withNamespace("serving-a")
            .withAnnotations<String, String>(exported.metadata.annotations).build()
        copy.additionalProperties["spec"] = exported.additionalProperties["spec"]
        client.genericKubernetesResources(INFERENCE_DEPLOYMENTS).inNamespace("serving-a").resource(copy).create()
        report("serving-a", "chat", "Ready", 1, "True", "MinimumReplicasAvailable")
        val recreated = obj()
        assertThat(recreated.metadata.uid).isNotEqualTo(exported.metadata.uid)

        assertCode(
            statusOf { rollbackExpecting("alice", recreated.metadata.uid, recreated.metadata.generation) },
            Status.Code.FAILED_PRECONDITION,
        )
        assertCode(statusOf { rollback("alice") }, Status.Code.FAILED_PRECONDITION)
        assertThat(storageUri(obj())).isEqualTo("stub://chat/r2")
    }

    /**
     * The CRD lets a deployment without an engine serve an empty storage URI, and the stub engine serves one.
     * A release from such a deployment must keep it as the rollback target, so that the rollback the release promises
     * exists.
     */
    @Test
    fun aReleaseFromAnEmptyStorageUriKeepsItForRollback() {
        @Suppress("UNCHECKED_CAST")
        editSpec { (it["model"] as MutableMap<String, Any?>)["storageUri"] = "" }
        report("serving-a", "chat", "Ready", 1, "True", "MinimumReplicasAvailable")
        val r = create("alice", "stub://chat/r2", "r2")
        assertThat(r.hasPrevious()).isTrue()
        assertThat(r.previous.storageUri).isEmpty()
        report("serving-a", "chat", "Ready", 1, "True", "MinimumReplicasAvailable")
        assertThat(rollback("alice").current.storageUri).isEmpty()
        assertThat(storageUri(obj())).isEqualTo("")
    }

    /**
     * The controller calls a deployment scaled to zero Ready, with reason ScaledToZero, and no replica serves.
     * A release there has no rollout to follow, so READY would claim a new revision serves when nothing does.
     * Writes are refused, and a stream that reaches Ready with no ready replica ends without READY.
     */
    @Test
    fun aDeploymentScaledToZeroIsNotReleasedOrReportedReady() {
        create("alice", "stub://chat/r2", "r2")
        editSpec { it["replicas"] = 0 }
        report("serving-a", "chat", "Ready", 0, "True", "ScaledToZero")
        assertCode(statusOf { create("alice", "stub://chat/r3", "r3") }, Status.Code.FAILED_PRECONDITION)
        assertCode(statusOf { rollback("alice") }, Status.Code.FAILED_PRECONDITION)
        assertThat(storageUri(obj())).isEqualTo("stub://chat/r2")
        assertCode(statusOf { streamFirst("victor") }, Status.Code.FAILED_PRECONDITION)
    }

    /**
     * An object Argo CD tracks is put back to Git on the next sync, so a release written here would be undone and the
     * stream's READY would describe a state that does not last.
     * Argo CD 2.x marks what it tracks with the app.kubernetes.io/instance label, and 3.x with an annotation; either
     * one refuses the write.
     */
    @Test
    fun aDeploymentArgoCdTracksIsNotWritten() {
        val labelled = obj()
        labelled.metadata.labels = mutableMapOf("app.kubernetes.io/instance" to "gpu-platform-serving")
        client.genericKubernetesResources(INFERENCE_DEPLOYMENTS).inNamespace("serving-a").resource(labelled).update()
        deployment("serving-a", "annotated", previous = """{"id":"r0","storageUri":"stub://chat/r0","image":"engine:v1","modelRevision":""}""")
        val annotated = obj(name = "annotated")
        annotated.metadata.annotations["argocd.argoproj.io/tracking-id"] = "gpu-platform-serving:platform.lkhun9311.github.io/InferenceDeployment:serving-a/annotated"
        client.genericKubernetesResources(INFERENCE_DEPLOYMENTS).inNamespace("serving-a").resource(annotated).update()

        assertCode(statusOf { create("alice", "stub://chat/r2", "r2") }, Status.Code.FAILED_PRECONDITION)
        assertCode(statusOf { create("root", "stub://chat/r2", "r2", name = "annotated") }, Status.Code.FAILED_PRECONDITION)
        assertCode(statusOf { rollback("alice", name = "annotated") }, Status.Code.FAILED_PRECONDITION)
        assertThat(storageUri(obj())).isEqualTo("stub://chat/r1")
        assertThat(storageUri(obj(name = "annotated"))).isEqualTo("stub://chat/r1")
        // Reading stays allowed: the stream only reports what the controller wrote.
        assertThat(streamFirst("victor").state).isEqualTo(RolloutState.ROLLOUT_STATE_READY)
    }

    private fun rollbackExpecting(user: String, expectUid: String, expectGeneration: Long): Release = runBlocking {
        stub.rollbackRelease(
            rollbackReleaseRequest {
                deployment = ref()
                uid = expectUid
                generation = expectGeneration
            },
            signedIn(user),
        )
    }

    /**
     * A caller that decided to revert r2 must not revert r3, which another caller released before the rollback arrived.
     * The expected UID and generation name the release being reverted, and a mismatch writes nothing.
     */
    @Test
    fun aRollbackPinnedToAnEarlierReleaseIsAborted() {
        val r2 = create("alice", "stub://chat/r2", "r2")
        report("serving-a", "chat", "Ready", 1, "True", "MinimumReplicasAvailable")
        val r3 = create("alice", "stub://chat/r3", "r3")
        report("serving-a", "chat", "Ready", 1, "True", "MinimumReplicasAvailable")

        assertCode(statusOf { rollbackExpecting("alice", r2.uid, r2.generation) }, Status.Code.ABORTED)
        assertCode(statusOf { rollbackExpecting("alice", "another-uid", r3.generation) }, Status.Code.ABORTED)
        assertThat(storageUri(obj())).isEqualTo("stub://chat/r3")
        assertThat(obj().metadata.annotations).containsKey(PREVIOUS_RELEASE_ANNOTATION)

        assertThat(rollbackExpecting("alice", r3.uid, r3.generation).current.storageUri).isEqualTo("stub://chat/r2")
    }

    /**
     * A fixed replica target of zero is refused as soon as the spec says so, before the controller has drained the old
     * replicas and reported Ready with none, because no replica will ever serve what the write restores.
     * Under autoscaling the target is the autoscaler's, not spec.replicas, so zero there is not refused by this rule.
     * The rule is exercised through a release, because these spec edits are made outside this API, and a rollback
     * after any such edit is refused on its own account.
     */
    @Test
    fun aFixedZeroReplicaTargetIsRefusedBeforeTheControllerReportsIt() {
        editSpec { it["replicas"] = 0 }
        // The controller has not drained yet, so only the spec can tell.
        report("serving-a", "chat", "Ready", 1, "True", "MinimumReplicasAvailable")
        assertCode(statusOf { create("alice", "stub://chat/r2", "r2") }, Status.Code.FAILED_PRECONDITION)
        assertThat(storageUri(obj())).isEqualTo("stub://chat/r1")

        editSpec { it["autoscaling"] = mutableMapOf("minReplicas" to 1, "maxReplicas" to 2) }
        report("serving-a", "chat", "Ready", 1, "True", "MinimumReplicasAvailable")
        assertThat(create("alice", "stub://chat/r2", "r2").current.storageUri).isEqualTo("stub://chat/r2")
    }

    /**
     * The gateway routes by spec.model.name, so a rollback after that name was changed outside this API would serve the
     * kept weights under another route; the name is part of what the recorded release has to still match.
     */
    @Test
    fun aRollbackAfterTheModelNameChangedIsRefused() {
        create("alice", "stub://chat/r2", "r2")
        @Suppress("UNCHECKED_CAST")
        editSpec { (it["model"] as MutableMap<String, Any?>)["name"] = "chat-renamed" }
        assertCode(statusOf { rollback("alice") }, Status.Code.FAILED_PRECONDITION)
        assertThat(storageUri(obj())).isEqualTo("stub://chat/r2")
    }

    /**
     * A namespace handed to another tenant after the first check, and before the object is read, is not written by the
     * tenant that held it: the check is made again after the read, because the object's version guards only the object.
     */
    @Test
    fun aNamespaceReassignedDuringTheCallIsNotWritten() {
        val live = KubernetesTenantNamespaces(client)
        var reads = 0
        val racing = object : TenantNamespaces {
            override fun namespace(namespace: String) = live.namespace(namespace)

            override fun read(): TenantNamespaces.Policies {
                val snapshot = live.read()
                if (reads++ == 0) {
                    client.genericKubernetesResources(GPU_QUOTA_POLICIES).withName("team-a").delete()
                    policy("team-a", "serving-z")
                    policy("team-c", "serving-a")
                }
                return snapshot
            }
        }
        val service = ModelReleaseService(KubernetesInferenceDeployments(client), racing, journal, TestAccess.byRole())
        val alice = Caller("alice", "", Role.TENANT_ADMIN, "team-a")
        assertThatThrownBy { service.create(ReleaseAttempt.create(alice, "serving-a", "chat", ModelRelease("r2", "stub://chat/r2", "", ""), ReleaseIntent.NONE)) }
            .isInstanceOf(ReleaseDeniedException::class.java)
        assertThat(storageUri(obj())).isEqualTo("stub://chat/r1")
    }

    /**
     * A namespace handed to another tenant between the first check and the read does not show the former tenant the
     * new tenant's deployment.
     * A read leaks the status, UID and condition message, and a terminal status ends a stream before its next poll.
     */
    @Test
    fun aNamespaceReassignedDuringAStatusReadIsNotShown() {
        val live = KubernetesTenantNamespaces(client)
        var reads = 0
        val racing = object : TenantNamespaces {
            override fun namespace(namespace: String) = live.namespace(namespace)

            override fun read(): TenantNamespaces.Policies {
                val snapshot = live.read()
                if (reads++ == 0) {
                    client.genericKubernetesResources(GPU_QUOTA_POLICIES).withName("team-a").delete()
                    policy("team-a", "serving-z")
                    policy("team-c", "serving-a")
                }
                return snapshot
            }
        }
        val service = ModelReleaseService(KubernetesInferenceDeployments(client), racing, journal, TestAccess.byRole())
        val alice = Caller("alice", "", Role.TENANT_ADMIN, "team-a")
        assertThatThrownBy { service.status(alice, "serving-a", "chat") }.isInstanceOf(ReleaseDeniedException::class.java)
    }

    /**
     * A namespace handed to another tenant after the check that follows the service's read, and before the update, is
     * not written by the tenant that held it.
     * The adapter reads the object once more before it updates, so the last check runs after that read.
     */
    @Test
    fun aNamespaceReassignedJustBeforeTheUpdateIsNotWritten() {
        val live = KubernetesTenantNamespaces(client)
        var reads = 0
        val racing = object : TenantNamespaces {
            override fun namespace(namespace: String) = live.namespace(namespace)

            override fun read(): TenantNamespaces.Policies {
                val snapshot = live.read()
                // The second read is the check after the service's own read; the handoff comes right after it.
                if (reads++ == 1) {
                    client.genericKubernetesResources(GPU_QUOTA_POLICIES).withName("team-a").delete()
                    policy("team-a", "serving-z")
                    policy("team-c", "serving-a")
                }
                return snapshot
            }
        }
        val service = ModelReleaseService(KubernetesInferenceDeployments(client), racing, journal, TestAccess.byRole())
        val alice = Caller("alice", "", Role.TENANT_ADMIN, "team-a")
        assertThatThrownBy { service.create(ReleaseAttempt.create(alice, "serving-a", "chat", ModelRelease("r2", "stub://chat/r2", "", ""), ReleaseIntent.NONE)) }
            .isInstanceOf(ReleaseDeniedException::class.java)
        assertThat(storageUri(obj())).isEqualTo("stub://chat/r1")
    }

    /**
     * The namespace's tenant label changes after the label was checked and before the final namespace lookup returns.
     * The final lookup is the last word on the namespace before the update or the reported status, so the owner it
     * shows must be checked as well as its liveness, or the tenant that lost the namespace still writes or reads there.
     */
    @Test
    fun aNamespaceRelabelledBeforeTheFinalLookupIsNotWrittenOrShown() {
        val live = KubernetesTenantNamespaces(client)
        // A write reads the namespace three times, the last just before the update, and a status read twice.
        // The relabel lands just before the last read, after every earlier check passed.
        var finalCall = 3
        var calls = 0
        val racing = object : TenantNamespaces {
            override fun read() = live.read()

            override fun namespace(namespace: String): Optional<TenantNamespaces.Namespace> {
                if (++calls == finalCall) {
                    relabel("serving-a", "team-c")
                }
                return live.namespace(namespace)
            }
        }
        val service = ModelReleaseService(KubernetesInferenceDeployments(client), racing, journal, TestAccess.byRole())
        val alice = Caller("alice", "", Role.TENANT_ADMIN, "team-a")
        assertThatThrownBy { service.create(ReleaseAttempt.create(alice, "serving-a", "chat", ModelRelease("r2", "stub://chat/r2", "", ""), ReleaseIntent.NONE)) }
            .isInstanceOf(ReleaseDeniedException::class.java)
        // The relabel came with the last read, so every check before it passed and only that read refused.
        assertThat(calls).isEqualTo(finalCall)
        assertThat(storageUri(obj())).isEqualTo("stub://chat/r1")

        relabel("serving-a", "team-a")
        finalCall = 2
        calls = 0
        assertThatThrownBy { service.status(alice, "serving-a", "chat") }.isInstanceOf(ReleaseDeniedException::class.java)
        assertThat(calls).isEqualTo(finalCall)
    }

    private fun relabel(namespace: String, tenant: String) {
        val ns = client.namespaces().withName(namespace).get()
        ns.metadata.labels[TENANT_LABEL] = tenant
        client.namespaces().resource(ns).update()
    }

    /**
     * In a namespace handed to another tenant during the lookup, a name that does not exist is refused the same way as
     * one that does, so the tenant that held it cannot tell which names exist.
     */
    @Test
    fun aMissingNameInANamespaceReassignedDuringTheLookupIsPermissionDenied() {
        val live = KubernetesTenantNamespaces(client)
        var reads = 0
        val racing = object : TenantNamespaces {
            override fun namespace(namespace: String) = live.namespace(namespace)

            override fun read(): TenantNamespaces.Policies {
                val snapshot = live.read()
                if (reads++ == 0) {
                    client.genericKubernetesResources(GPU_QUOTA_POLICIES).withName("team-a").delete()
                    policy("team-a", "serving-z")
                    policy("team-c", "serving-a")
                }
                return snapshot
            }
        }
        val service = ModelReleaseService(KubernetesInferenceDeployments(client), racing, journal, TestAccess.byRole())
        val alice = Caller("alice", "", Role.TENANT_ADMIN, "team-a")
        assertThatThrownBy { service.status(alice, "serving-a", "absent") }.isInstanceOf(ReleaseDeniedException::class.java)
    }

    /**
     * A namespace handed to another tenant after the service's last check, while the object is deleted or changed, is
     * refused the same way in both cases.
     * The adapter's own read would otherwise answer NOT_FOUND for one and ABORTED for the other, which tells the tenant
     * that lost the namespace what happened to an object it may no longer see.
     */
    @Test
    fun aHandoffDuringTheWritesOwnReadIsPermissionDeniedWhateverTheObjectDid() {
        for (change in listOf("delete", "edit")) {
            deployment("serving-a", "h-$change")
            val live = KubernetesTenantNamespaces(client)
            var reads = 0
            val racing = object : TenantNamespaces {
                override fun namespace(namespace: String) = live.namespace(namespace)

                override fun read(): TenantNamespaces.Policies {
                    val snapshot = live.read()
                    // The second read is the check after the service's own read; both changes come right after it.
                    if (reads++ == 1) {
                        if (change == "delete") {
                            client.genericKubernetesResources(INFERENCE_DEPLOYMENTS).inNamespace("serving-a").withName("h-$change").delete()
                        } else {
                            editSpec(name = "h-$change") { it["image"] = "engine:edited" }
                        }
                        client.genericKubernetesResources(GPU_QUOTA_POLICIES).withName("team-a").delete()
                        policy("team-a", "serving-z")
                        policy("team-c", "serving-a")
                    }
                    return snapshot
                }
            }
            val service = ModelReleaseService(KubernetesInferenceDeployments(client), racing, journal, TestAccess.byRole())
            val alice = Caller("alice", "", Role.TENANT_ADMIN, "team-a")
            assertThatThrownBy {
                service.create(ReleaseAttempt.create(alice, "serving-a", "h-$change", ModelRelease("r2", "stub://chat/r2", "", ""), ReleaseIntent.NONE))
            }.describedAs(change).isInstanceOf(ReleaseDeniedException::class.java)
            // The fixture's policies are put back for the next case.
            client.genericKubernetesResources(GPU_QUOTA_POLICIES).withName("team-c").delete()
            client.genericKubernetesResources(GPU_QUOTA_POLICIES).withName("team-a").delete()
            policy("team-a", "serving-a")
        }
    }

    /**
     * An engine profile changed outside this API after a release leaves every release field as it was, so only the
     * recorded engine shows that the kept release would come back under a configuration it never ran with.
     */
    @Test
    fun aRollbackAfterAnOutsideEngineProfileChangeIsRefused() {
        editSpec { it["engine"] = mutableMapOf("vllm" to mutableMapOf("profile" to "v0.27.1-a10g", "modelRevision" to "a".repeat(40))) }
        report("serving-a", "chat", "Ready", 1, "True", "MinimumReplicasAvailable")
        create("alice", "stub://chat/r2", "r2")
        @Suppress("UNCHECKED_CAST")
        editSpec { ((it["engine"] as MutableMap<String, Any?>)["vllm"] as MutableMap<String, Any?>)["profile"] = "v0.27.1-l40s" }
        assertCode(statusOf { rollback("alice") }, Status.Code.FAILED_PRECONDITION)
        assertThat(storageUri(obj())).isEqualTo("stub://chat/r2")
    }

    /**
     * HoldCap turned on outside this API changes the engine's command line without touching spec.engine or any
     * release field, so the kept release restored under it would run in an admission mode it never ran in.
     */
    @Test
    fun aRollbackAfterAnOutsideAdmissionModeChangeIsRefused() {
        editSpec { it["engine"] = mutableMapOf("vllm" to mutableMapOf("profile" to "v0.27.1-a10g", "modelRevision" to "a".repeat(40))) }
        report("serving-a", "chat", "Ready", 1, "True", "MinimumReplicasAvailable")
        create("alice", "stub://chat/r2", "r2")
        editSpec { it["admission"] = mutableMapOf("mode" to "HoldCap") }
        assertCode(statusOf { rollback("alice") }, Status.Code.FAILED_PRECONDITION)
        assertThat(storageUri(obj())).isEqualTo("stub://chat/r2")
    }

    /**
     * The serving port and the GPU count shape the Pods the kept release would run in, its probes and its devices, so a
     * change to either outside this API leaves the kept release unable to say it ran that way.
     */
    @Test
    fun aRollbackAfterAnOutsidePortOrGpuCountChangeIsRefused() {
        for ((field, value) in listOf("port" to 8081, "gpuCount" to 1)) {
            val name = "rt-${field.lowercase()}"
            deployment("serving-a", name)
            create("alice", "stub://chat/r2", "r2", name = name)
            editSpec(name = name) { it[field] = value }
            assertCode(statusOf { rollback("alice", name = name) }, Status.Code.FAILED_PRECONDITION)
            assertThat(storageUri(obj(name = name))).describedAs(field).isEqualTo("stub://chat/r2")
        }
    }

    /** The same release on an unchanged engine still rolls back, so the refusal above is the profile's. */
    @Test
    fun aRollbackOnTheEngineItWasReleasedWithIsAllowed() {
        editSpec { it["engine"] = mutableMapOf("vllm" to mutableMapOf("profile" to "v0.27.1-a10g", "modelRevision" to "a".repeat(40))) }
        report("serving-a", "chat", "Ready", 1, "True", "MinimumReplicasAvailable")
        create("alice", "stub://chat/r2", "r2")
        assertThat(rollback("alice").current.storageUri).isEqualTo("stub://chat/r1")
    }

    /**
     * A GPUQuotaPolicy that names a namespace another tenant owns does not make it the policy's tenant's.
     * The namespace's tenant label is what the tenant bundle set, and a policy provisioned against the wrong namespace
     * would otherwise let its tenant replace the model another tenant is served, and read its status.
     */
    @Test
    fun aPolicyAimedAtAnotherTenantsNamespaceGrantsNothing() {
        tenantNamespace("serving-c", "team-b")
        policy("team-d", "serving-c")
        deployment("serving-c", "chat")
        val service = ModelReleaseService(KubernetesInferenceDeployments(client), KubernetesTenantNamespaces(client), journal, TestAccess.byRole())
        val dave = Caller("dave", "", Role.TENANT_ADMIN, "team-d")
        assertThatThrownBy { service.create(ReleaseAttempt.create(dave, "serving-c", "chat", ModelRelease("r2", "stub://chat/r2", "", ""), ReleaseIntent.NONE)) }
            .isInstanceOf(ReleaseDeniedException::class.java)
        assertThatThrownBy { service.status(dave, "serving-c", "chat") }.isInstanceOf(ReleaseDeniedException::class.java)
        assertThat(storageUri(obj(namespace = "serving-c"))).isEqualTo("stub://chat/r1")
        // A namespace with no tenant label is no tenant's either.
        tenantNamespace("serving-e", null)
        policy("team-e", "serving-e")
        deployment("serving-e", "chat")
        val erin = Caller("erin", "", Role.TENANT_ADMIN, "team-e")
        assertThatThrownBy { service.status(erin, "serving-e", "chat") }.isInstanceOf(ReleaseDeniedException::class.java)
    }

    /**
     * A viewer can never write, so its write is refused before the cluster is read.
     * Otherwise an apiserver outage would answer it UNAVAILABLE, which the fixed refusal is meant to make impossible.
     */
    @Test
    fun aViewersWriteIsRefusedWithoutReadingTheCluster() {
        val down = object : TenantNamespaces {
            override fun read(): TenantNamespaces.Policies =
                throw ClusterUnavailableException("the Kubernetes API is unavailable", null)

            override fun namespace(namespace: String): Optional<TenantNamespaces.Namespace> =
                throw ClusterUnavailableException("the Kubernetes API is unavailable", null)
        }
        val service = ModelReleaseService(KubernetesInferenceDeployments(client), down, journal, TestAccess.byRole())
        val viewer = Caller("victor", "", Role.VIEWER, "team-a")
        assertThatThrownBy { service.create(ReleaseAttempt.create(viewer, "serving-a", "chat", ModelRelease("r2", "stub://chat/r2", "", ""), ReleaseIntent.NONE)) }
            .isInstanceOf(ReleaseDeniedException::class.java)
        assertThatThrownBy { service.rollback(ReleaseAttempt.rollback(viewer, "serving-a", "chat", ReleaseIntent.NONE)) }.isInstanceOf(ReleaseDeniedException::class.java)
    }

    /**
     * After the route was renamed outside this API, what serves is no longer the recorded release, so the next release
     * keeps it as an unnamed predecessor rather than under the old route's release ID.
     */
    @Test
    fun aRenamedRouteIsKeptUnderNoReleaseName() {
        create("alice", "stub://chat/r2", "r2")
        @Suppress("UNCHECKED_CAST")
        editSpec { (it["model"] as MutableMap<String, Any?>)["name"] = "chat-renamed" }
        report("serving-a", "chat", "Ready", 1, "True", "MinimumReplicasAvailable")
        val r3 = create("alice", "stub://chat/r3", "r3")
        assertThat(r3.previous.storageUri).isEqualTo("stub://chat/r2")
        assertThat(r3.previous.releaseId).isEmpty()
    }

    // --- authorisation -------------------------------------------------------------------------------------------

    /**
     * Another tenant's namespace is refused for every RPC, before the object is read, and nothing is written.
     * A deployment that does not exist there is refused the same way, so the answer does not reveal what exists.
     */
    @Test
    fun aCallIntoAnotherTenantsNamespaceIsPermissionDenied() {
        val before = obj()
        assertCode(statusOf { create("bob", "stub://chat/evil", "evil") }, Status.Code.PERMISSION_DENIED)
        assertCode(statusOf { rollback("bob") }, Status.Code.PERMISSION_DENIED)
        assertCode(statusOf { streamFirst("bob") }, Status.Code.PERMISSION_DENIED)
        assertCode(statusOf { create("bob", "stub://chat/evil", "evil", name = "absent") }, Status.Code.PERMISSION_DENIED)
        val after = obj()
        assertThat(storageUri(after)).isEqualTo("stub://chat/r1")
        assertThat(after.metadata.resourceVersion).isEqualTo(before.metadata.resourceVersion)
        // The same caller may act in its own namespace, so the refusal above is the namespace's and not the role's.
        assertThat(create("bob", "stub://chat/b2", "b2", namespace = "serving-b").current.releaseId).isEqualTo("b2")
    }

    @Test
    fun aViewerWatchesButCannotReleaseAndAUsageReaderDoesNeither() {
        assertCode(statusOf { create("victor", "stub://chat/r2", "r2") }, Status.Code.PERMISSION_DENIED)
        assertCode(statusOf { rollback("victor") }, Status.Code.PERMISSION_DENIED)
        assertThat(streamFirst("victor").state).isEqualTo(RolloutState.ROLLOUT_STATE_READY)
        assertCode(statusOf { create("billing", "stub://chat/r2", "r2") }, Status.Code.PERMISSION_DENIED)
        assertCode(statusOf { streamFirst("billing") }, Status.Code.PERMISSION_DENIED)
    }

    @Test
    fun anAdminActsInAnyNamespace() {
        assertThat(create("root", "stub://chat/r2", "r2", namespace = "serving-b").current.releaseId).isEqualTo("r2")
    }

    /** A tenant whose policy is gone has no namespace, as the gateway then routes it nowhere. */
    @Test
    fun aTenantWithoutAPolicyHasNoNamespace() {
        client.genericKubernetesResources(GPU_QUOTA_POLICIES).withName("team-b").delete()
        assertCode(statusOf { create("bob", "stub://chat/b2", "b2", namespace = "serving-b") }, Status.Code.PERMISSION_DENIED)
    }

    @Test
    fun theInterceptorStillRefusesMissingCredentials() {
        val status = statusOf {
            runBlocking { stub.rollbackRelease(rollbackReleaseRequest { deployment = ref() }, Metadata()) }
        }
        assertCode(status, Status.Code.UNAUTHENTICATED)
    }
}
