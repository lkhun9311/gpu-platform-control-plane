package io.github.lkhun9311.gpuaas.controlapi.release.grpc

import io.fabric8.kubernetes.client.KubernetesClient
import io.fabric8.kubernetes.client.server.mock.EnableKubernetesMockClient
import io.github.lkhun9311.gpuaas.controlapi.PostgresTest
import io.github.lkhun9311.gpuaas.controlapi.grpc.ClusterCalls
import io.github.lkhun9311.gpuaas.controlapi.grpc.GrpcServices
import io.github.lkhun9311.gpuaas.controlapi.grpc.InProcessGrpc
import io.github.lkhun9311.gpuaas.controlapi.grpc.assertCode
import io.github.lkhun9311.gpuaas.controlapi.grpc.signedIn
import io.github.lkhun9311.gpuaas.controlapi.grpc.statusOf
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.ModelReleaseServiceGrpcKt.ModelReleaseServiceCoroutineStub
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.Release
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.RolloutState
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.createReleaseRequest
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.deploymentRef
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.releaseSpec
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.rollbackReleaseRequest
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.streamRolloutRequest
import io.github.lkhun9311.gpuaas.controlapi.release.ModelReleaseService
import io.github.lkhun9311.gpuaas.controlapi.release.kubernetes.KubernetesInferenceDeployments
import io.github.lkhun9311.gpuaas.controlapi.release.kubernetes.KubernetesTenantNamespaces
import io.github.lkhun9311.gpuaas.controlapi.release.port.ReleaseJournal
import io.github.lkhun9311.gpuaas.controlapi.security.TestAccess
import io.grpc.Status
import java.time.Duration
import kotlinx.coroutines.flow.toList
import kotlinx.coroutines.runBlocking
import org.assertj.core.api.Assertions.assertThat
import org.junit.jupiter.api.AfterEach
import org.junit.jupiter.api.BeforeEach
import org.junit.jupiter.api.Test
import org.springframework.beans.factory.annotation.Autowired

/**
 * Who owns an object's releases: the API writes only an object whose label hands them to it.
 *
 * Mutations that turn this red: skip the owner check in ModelReleaseService.requireWritable; accept any value of the
 * label; skip the Argo CD check on a marked object.
 */
@EnableKubernetesMockClient(crud = true)
class ReleaseOwnershipTest : PostgresTest() {

    @Autowired lateinit var production: GrpcServices

    @Autowired lateinit var journal: ReleaseJournal

    lateinit var client: KubernetesClient

    private lateinit var cluster: ReleaseCluster
    private lateinit var server: InProcessGrpc
    private lateinit var stub: ModelReleaseServiceCoroutineStub

    @BeforeEach
    fun start() {
        cluster = ReleaseCluster(client)
        cluster.tenant()
        val releases = ModelReleaseService(KubernetesInferenceDeployments(client), KubernetesTenantNamespaces(client), journal, TestAccess.byRole())
        val service = ModelReleaseGrpcService(
            releases, EveryReplicaServes, journal, ClusterCalls(Duration.ofSeconds(5)), Duration.ofSeconds(20), Duration.ofMillis(20), Duration.ofMillis(20),
        )
        server = InProcessGrpc(GrpcServices(listOf(service), production.auth))
        stub = ModelReleaseServiceCoroutineStub(server.channel)
    }

    @AfterEach
    fun stop() = server.close()

    private fun create(id: String, user: String = "alice", uid: String = "", generation: Long = 0, operation: String = ""): Release =
        runBlocking {
            stub.createRelease(
                createReleaseRequest {
                    deployment = ref()
                    release = releaseSpec {
                        releaseId = id
                        storageUri = "stub://chat/$id"
                    }
                    expectedUid = uid
                    expectedGeneration = generation
                    operationId = operation
                },
                signedIn(user),
            )
        }

    private fun rollback(): Release =
        runBlocking { stub.rollbackRelease(rollbackReleaseRequest { deployment = ref() }, signedIn("alice")) }

    private fun read(): List<RolloutState> = runBlocking {
        stub.streamRollout(streamRolloutRequest { deployment = ref() }, signedIn("victor")).toList().map { it.state }
    }

    private fun ref() = deploymentRef {
        namespace = "serving-a"
        name = "chat"
    }

    private fun mark(owner: String?) = cluster.edit {
        it.metadata.labels = owner?.let { o -> mutableMapOf(OWNER_LABEL to o) } ?: mutableMapOf()
    }

    /** Applied by hand, by Helm or by Flux: nothing on it says that this API may write it, an admin's call included. */
    @Test
    fun anUnmarkedObjectIsReadAndNotWritten() {
        cluster.deployment(owner = null)

        for (user in listOf("alice", "root")) {
            val refused = statusOf { create("r2", user) }
            assertCode(refused, Status.Code.FAILED_PRECONDITION)
            assertThat(refused.description).contains("$OWNER_LABEL=control-api")
        }
        assertThat(cluster.serves()).isEqualTo("stub://chat/r1")
        assertThat(read()).containsExactly(RolloutState.ROLLOUT_STATE_READY)
    }

    @Test
    fun aMarkedObjectIsReadAndWritten() {
        cluster.deployment()

        assertThat(create("r2").current.storageUri).isEqualTo("stub://chat/r2")
        cluster.ready()
        assertThat(read()).containsExactly(RolloutState.ROLLOUT_STATE_READY)
        assertThat(rollback().current.storageUri).isEqualTo("stub://chat/r1")
        // The marker is the owner's to set and to take back, so a write leaves it as it was.
        assertThat(cluster.get().metadata.labels).containsEntry(OWNER_LABEL, "control-api")
    }

    /** Argo CD puts a tracked object back at its next sync whatever the marker says, so two owners are a conflict. */
    @Test
    fun aMarkedObjectArgoCdTracksIsReadAndNotWritten() {
        cluster.deployment()
        cluster.edit { it.metadata.labels["app.kubernetes.io/instance"] = "serving" }

        val refused = statusOf { create("r2") }

        assertCode(refused, Status.Code.FAILED_PRECONDITION)
        assertThat(refused.description).contains("two owners").contains(OWNER_LABEL).contains("Argo CD")
        assertThat(cluster.serves()).isEqualTo("stub://chat/r1")
        assertThat(read()).containsExactly(RolloutState.ROLLOUT_STATE_READY)
    }

    @Test
    fun anObjectMarkedForAnotherOwnerIsRefusedByItsName() {
        cluster.deployment(owner = "release-pipeline")

        val refused = statusOf { create("r2") }

        assertCode(refused, Status.Code.FAILED_PRECONDITION)
        assertThat(refused.description).contains("release-pipeline")
        assertThat(cluster.serves()).isEqualTo("stub://chat/r1")
    }

    /**
     * An object this API released before the marker existed is not taken as its own.
     * Its kept release stays, and the rollback works once the owner has marked it.
     */
    @Test
    fun anObjectReleasedBeforeTheMarkerExistedKeepsItsRollbackUntilItIsMarked() {
        cluster.deployment()
        create("r2")
        mark(null)

        assertCode(statusOf { rollback() }, Status.Code.FAILED_PRECONDITION)
        assertThat(cluster.serves()).isEqualTo("stub://chat/r2")

        mark("control-api")
        assertThat(rollback().current.storageUri).isEqualTo("stub://chat/r1")
    }

    /** The answer to a retry writes nothing, so an object handed to another owner since still gives it. */
    @Test
    fun aFinishedOperationIsAnsweredAfterTheObjectChangedOwner() {
        cluster.deployment()
        val uid = cluster.uid()
        val gen = cluster.generation()
        val first = create("r2", uid = uid, generation = gen, operation = "op-1")
        mark(null)

        assertThat(create("r2", uid = uid, generation = gen, operation = "op-1")).isEqualTo(first)
    }
}
