package io.github.lkhun9311.gpuaas.controlapi.compute

import com.fasterxml.jackson.databind.JsonNode
import com.fasterxml.jackson.databind.ObjectMapper
import io.fabric8.kubernetes.api.model.GenericKubernetesResource
import io.fabric8.kubernetes.api.model.ObjectMetaBuilder
import io.fabric8.kubernetes.api.model.OwnerReferenceBuilder
import io.fabric8.kubernetes.api.model.Quantity
import io.fabric8.kubernetes.api.model.ResourceQuotaBuilder
import io.fabric8.kubernetes.client.ConfigBuilder
import io.fabric8.kubernetes.client.KubernetesClient
import io.fabric8.kubernetes.client.KubernetesClientBuilder
import io.fabric8.kubernetes.client.dsl.base.ResourceDefinitionContext
import io.fabric8.kubernetes.client.server.mock.EnableKubernetesMockClient
import io.fabric8.kubernetes.client.server.mock.KubernetesMockServer
import io.github.lkhun9311.gpuaas.controlapi.PostgresTest
import io.github.lkhun9311.gpuaas.controlapi.compute.kubernetes.KubernetesTenantCompute
import io.github.lkhun9311.gpuaas.controlapi.compute.kubernetes.LOCAL_QUEUES
import io.github.lkhun9311.gpuaas.controlapi.compute.kubernetes.ML_TRAINING_JOBS
import io.github.lkhun9311.gpuaas.controlapi.compute.port.TenantCompute
import io.github.lkhun9311.gpuaas.controlapi.config.Role
import io.github.lkhun9311.gpuaas.controlapi.release.TenantDeploymentsTest
import io.github.lkhun9311.gpuaas.controlapi.release.grpc.ReleaseCluster
import io.github.lkhun9311.gpuaas.controlapi.release.kubernetes.GPU_QUOTA_POLICIES
import io.github.lkhun9311.gpuaas.controlapi.release.port.TenantNamespaces
import io.github.lkhun9311.gpuaas.controlapi.security.Caller
import io.github.lkhun9311.gpuaas.controlapi.tenant.TenantService
import java.net.ServerSocket
import java.time.Duration
import org.assertj.core.api.Assertions.assertThat
import org.junit.jupiter.api.BeforeEach
import org.junit.jupiter.api.Test
import org.junit.jupiter.params.ParameterizedTest
import org.junit.jupiter.params.provider.CsvSource
import org.junit.jupiter.params.provider.ValueSource
import org.springframework.beans.factory.annotation.Autowired
import org.springframework.boot.test.autoconfigure.web.servlet.AutoConfigureMockMvc
import org.springframework.context.annotation.Import
import org.springframework.security.test.web.servlet.request.SecurityMockMvcRequestPostProcessors.httpBasic
import org.springframework.test.web.servlet.MockMvc
import org.springframework.test.web.servlet.request.MockMvcRequestBuilders.get
import org.springframework.transaction.support.TransactionTemplate

/** Stands in the image, the command and the annotations of every fixture, and may be in no answer. */
private const val HIDDEN = "PLANTED-SPEC-VALUE"

private val ROUTES = listOf("training-jobs", "queues", "quota")

/**
 * A tenant's people read their own training jobs, queues and quota over REST, in words that name nobody else.
 * The apiserver is fabric8's stand-in; PermissionTest asks the routes as everyone who may not read them.
 *
 * Mutations that turn this red: read a namespace that OwnNamespace did not check; put the controller's reason or
 * message into an answer; count a ResourceQuota the policy does not own; answer an outage with an empty list; drop
 * refuseParameters.
 */
@AutoConfigureMockMvc
@EnableKubernetesMockClient(crud = true)
@Import(TenantDeploymentsTest.Cluster::class)
class TenantComputeTest : PostgresTest() {

    /** The cluster each test sets up, because the application's own client is made before the test's apiserver. */
    class Switch : TenantCompute {
        lateinit var to: TenantCompute
        override fun namespaces(): TenantNamespaces = to.namespaces()
        override fun jobs(namespace: String) = to.jobs(namespace)
        override fun queues(namespace: String) = to.queues(namespace)
        override fun quota(tenant: String, namespace: String) = to.quota(tenant, namespace)
    }

    @Autowired lateinit var mvc: MockMvc
    @Autowired lateinit var tenants: TenantService
    @Autowired lateinit var tx: TransactionTemplate
    @Autowired lateinit var json: ObjectMapper
    @Autowired lateinit var compute: Switch

    lateinit var client: KubernetesClient

    @BeforeEach
    fun start() {
        val root = Caller("root", null, Role.ADMIN, null)
        for (t in listOf("team-a", "team-b").filter { tenants.find(it).isEmpty }) {
            tx.executeWithoutResult { tenants.create(root, t, t) }
        }
        compute.to = KubernetesTenantCompute(client)
    }

    private fun bothTenants() {
        val cluster = ReleaseCluster(client)
        cluster.tenant("team-a", "space-a")
        cluster.tenant("team-b", "space-b")
    }

    private fun read(route: String, user: String = "victor", tenant: String = "team-a"): Pair<Int, JsonNode> {
        val res = mvc.perform(get("/api/v1/tenants/$tenant/$route").with(httpBasic(user, "$user-pw"))).andReturn().response
        return res.status to json.readTree(res.contentAsString.ifEmpty { "null" })
    }

    private fun put(kind: ResourceDefinitionContext, name: String, namespace: String, spec: Map<String, Any?>, status: Map<String, Any?>, owner: GenericKubernetesResource? = null) {
        client.genericKubernetesResources(kind).inNamespace(namespace).resource(
            GenericKubernetesResource().apply {
                apiVersion = "${kind.group}/${kind.version}"
                this.kind = kind.kind
                metadata = ObjectMetaBuilder().withName(name).withNamespace(namespace).addToAnnotations("note", HIDDEN).build()
                owner?.let { metadata.ownerReferences = listOf(reference(it)) }
                additionalProperties["spec"] = spec
                additionalProperties["status"] = status
            },
        ).create()
    }

    private fun reference(policy: GenericKubernetesResource) = OwnerReferenceBuilder().withApiVersion(policy.apiVersion)
        .withKind(policy.kind).withName(policy.metadata.name).withUid(policy.metadata.uid).withController(true).build()

    private fun job(name: String, namespace: String, status: Map<String, Any?>, spec: Map<String, Any?> = emptyMap()) = put(
        ML_TRAINING_JOBS, name, namespace,
        mapOf("queue" to "gpu-team-a", "image" to HIDDEN, "command" to listOf(HIDDEN), "gpuCount" to 2) + spec, status,
    )

    private fun queue(name: String, namespace: String, active: String?, used: String = "3", owner: GenericKubernetesResource? = null) = put(
        LOCAL_QUEUES, name, namespace, mapOf("clusterQueue" to "shared-$HIDDEN"),
        if (active == null) emptyMap() else mapOf(
            "conditions" to listOf(mapOf("type" to "Active", "status" to active, "reason" to HIDDEN, "message" to HIDDEN)),
            "flavorUsage" to listOf(mapOf("name" to "gpu", "resources" to listOf(mapOf("name" to "nvidia.com/gpu", "total" to used), mapOf("name" to "cpu", "total" to "64")))),
            "pendingWorkloads" to 4, "admittedWorkloads" to 1,
        ),
        owner,
    )

    /** Fills team-a's policy in and answers it. */
    private fun policy(training: Boolean, phase: String = "Synced", caps: Map<String, Int> = mapOf()): GenericKubernetesResource {
        val policies = client.genericKubernetesResources(GPU_QUOTA_POLICIES)
        val p = policies.withName("team-a").get()
        p.additionalProperties["spec"] = mapOf(
            "tenant" to "team-a", "targetNamespace" to "space-a", "trainingQuota" to training,
            "limits" to mapOf("gpuCount" to 8), "rateLimit" to mapOf("requestsPerMinute" to 60, "burst" to 10),
        ) + caps
        p.additionalProperties["status"] = mapOf("phase" to phase, "conditions" to listOf(mapOf("type" to "Synced", "status" to "False", "reason" to HIDDEN, "message" to HIDDEN)))
        return policies.resource(p).update()
    }

    private fun resourceQuota(owner: GenericKubernetesResource?) {
        val q = ResourceQuotaBuilder().withNewMetadata().withName("gpuquota-team-a").withNamespace("space-a").endMetadata()
            .withNewStatus().addToUsed("requests.nvidia.com/gpu", Quantity("5")).endStatus().build()
        owner?.let { q.metadata.ownerReferences = listOf(reference(it)) }
        client.resourceQuotas().inNamespace("space-a").resource(q).create()
    }

    @ParameterizedTest
    @ValueSource(strings = ["alice", "victor", "root"])
    fun aTenantsPeopleAndAnAdministratorReadWhatIsItsOwn(user: String) {
        bothTenants()
        for ((ns, name) in listOf("space-a" to "mine", "space-b" to "theirs")) {
            job(name, ns, mapOf("phase" to "Running"))
            queue(name, ns, "True")
        }
        policy(training = false)
        for (route in listOf("training-jobs", "queues")) {
            val (status, body) = read(route, user)
            assertThat(status).isEqualTo(200)
            assertThat(body["items"].map { it["name"].asText() }).containsExactly("mine")
            assertThat(body["truncated"].asBoolean()).isFalse()
        }
        assertThat(read("quota", user).second["gpuLimit"].asInt()).isEqualTo(8)
    }

    @Test
    fun noAnswerHoldsASpecTheControllersWordsOrAnotherName() {
        bothTenants()
        job(
            "train", "space-a",
            mapOf(
                "phase" to "Failed", "readyRanks" to 0, "admittedAt" to "2026-12-28T00:00:00Z", "admitToRunningSeconds" to "2.180",
                "attempts" to listOf(mapOf("number" to 1, "state" to "Stopped", "waitingFor" to "node-7 held by team-b", "nodes" to listOf("node-7"), "jobUID" to HIDDEN)),
                "conditions" to listOf(mapOf("type" to "JobSynced", "status" to "False", "reason" to "RestartsExhausted", "message" to "$HIDDEN https://apiserver.internal")),
            ),
            mapOf("distributed" to mapOf("worldSize" to 4, "maxRestarts" to 1), "stateVolume" to mapOf("claimName" to HIDDEN)),
        )
        queue("gpu-team-a", "space-a", "False")
        policy(training = false, phase = "Degraded")
        val all = ROUTES.map { read(it) }
        assertThat(all.map { it.first }).containsOnly(200)
        assertThat(all.joinToString { it.second.toString() }).doesNotContain(HIDDEN, "node-7", "team-b", "space-", "apiserver", "RestartsExhausted", "Degraded")

        val j = all[0].second.at("/items/0")
        assertThat(j.fieldNames().asSequence().toList()).containsExactlyInAnyOrder(
            "name", "queue", "state", "pods", "gpusPerPod", "gpus", "readyRanks", "attempts", "maxRestarts", "createdAt",
            "admittedAt", "runningAt", "secondsToStart", "changedAt", "reason",
        )
        assertThat(j["gpus"].asInt()).isEqualTo(8)
        assertThat(j["readyRanks"].isInt).isTrue()
        assertThat(j["runningAt"].isNull).isTrue()
        assertThat(j["secondsToStart"].asText()).isEqualTo("2.180")
        assertThat(j.at("/reason/code").asText()).isEqualTo("RESTARTS_USED_UP")
        assertThat(all[1].second.at("/items/0").fieldNames().asSequence().toList())
            .containsExactlyInAnyOrder("name", "state", "gpusUsed", "waiting", "admitted", "message")
        assertThat(all[2].second["state"].asText()).isEqualTo("PROBLEM")
    }

    @ParameterizedTest
    @CsvSource("'',WAITING,NOT_PICKED_UP", "Pending,WAITING,WAITING_FOR_QUOTA", "Admitted,STARTING,STARTING", "Running,RUNNING,", "Succeeded,SUCCEEDED,", "Failed,FAILED,JOB_FAILED", "Novel,UNKNOWN,UNKNOWN")
    fun aJobsPhaseIsSaidInWordsATenantCanUse(phase: String, state: String, code: String?) {
        bothTenants()
        job("train", "space-a", mapOf("phase" to phase))
        val j = read("training-jobs").second.at("/items/0")
        assertThat(j["state"].asText()).isEqualTo(state)
        assertThat(j["reason"].takeUnless { it.isNull }?.get("code")?.asText()).isEqualTo(code)
        // A job that is no group has no ranks, which is not the same as none ready.
        assertThat(j["readyRanks"].isNull).isTrue()
    }

    @Test
    fun aQueueNobodyLookedAtHasNoNumbers() {
        bothTenants()
        queue("closed", "space-a", "False")
        queue("new", "space-a", null)
        queue("open", "space-a", "True")
        val (closed, new, open) = read("queues").second["items"].toList()
        assertThat(listOf(closed, new, open).map { it["state"].asText() }).containsExactly("CLOSED", "UNKNOWN", "OPEN")
        assertThat(listOf("gpusUsed", "waiting", "admitted").map { new[it].isNull }).containsOnly(true)
        assertThat(listOf(open["gpusUsed"], open["waiting"], open["admitted"]).map { it.asInt() }).containsExactly(3, 4, 1)
        assertThat(open["message"].isNull).isTrue()
        assertThat(closed["message"].asText()).isNotBlank()
    }

    @Test
    fun theUseOfAQuotaComesFromWhatThePolicyOwnsOrIsNotKnown() {
        bothTenants()
        val policy = policy(training = false)
        assertThat(read("quota").second["gpusUsed"].isNull).describedAs("nothing counted yet").isTrue()
        resourceQuota(owner = null)
        assertThat(read("quota").second["gpusUsed"].isNull).describedAs("somebody else's count").isTrue()
        client.resourceQuotas().inNamespace("space-a").withName("gpuquota-team-a").delete()
        resourceQuota(policy)
        val serving = read("quota").second
        assertThat(serving["gpusUsed"].asInt() to serving["usedFrom"].asText()).isEqualTo(5 to "NAMESPACE")
        assertThat(serving["requestsPerMinute"].asInt() to serving["burst"].asInt()).isEqualTo(60 to 10)
        // A cap nobody set is null, and so is one of zero, which the gateway reads as none.
        assertThat(serving["maxOutputTokens"].isNull && serving["maxOpenRequests"].isNull).isTrue()
        policy(training = false, caps = mapOf("maxOutputTokens" to 0, "maxOpenRequests" to 4))
        val capped = read("quota").second
        assertThat(capped["maxOutputTokens"].isNull to capped["maxOpenRequests"].asInt()).isEqualTo(true to 4)

        policy(training = true)
        queue("gpu-team-a", "space-a", "True", used = "7", owner = policy)
        val training = read("quota").second
        assertThat(training["gpusUsed"].asInt() to training["usedFrom"].asText()).isEqualTo(7 to "TRAINING_QUEUE")
        assertThat(training["state"].asText() to training["message"].isNull).isEqualTo("ACTIVE" to true)
    }

    @ParameterizedTest
    @ValueSource(strings = ["training-jobs", "queues", "quota"])
    fun aNamespaceThatIsNotTheTenantsOwnIsNeverShown(route: String) {
        assertThat(read(route).second["code"].asText()).isEqualTo("no_namespace")
        bothTenants()
        job("train", "space-a", mapOf("phase" to "Running"))
        // The namespace changes hands under the policy, which still names it.
        client.namespaces().withName("space-a").edit { n -> n.apply { metadata.labels = mapOf("platform.lkhun9311.github.io/tenant" to "team-b") } }
        val (status, body) = read(route)
        assertThat(status to body["code"].asText()).isEqualTo(404 to "no_namespace")
    }

    @ParameterizedTest
    @ValueSource(strings = ["training-jobs", "queues", "quota"])
    fun aParameterIsRefusedAndAnAbsentTenantIsSaidToAnAdministrator(route: String) {
        bothTenants()
        for (query in listOf("limit=1", "namespace=space-b", "a=1&a=2")) {
            val res = mvc.perform(get("/api/v1/tenants/team-a/$route?$query").with(httpBasic("root", "root-pw"))).andReturn().response
            assertThat(res.status).describedAs(query).isEqualTo(400)
        }
        assertThat(read(route, "root", "no-such-tenant").first).isEqualTo(404)
    }

    @Test
    fun aListThatWasCutSaysSo() {
        val server = KubernetesMockServer(false)
        server.init()
        try {
            val policies = """{"kind":"GPUQuotaPolicyList","apiVersion":"platform.lkhun9311.github.io/v1","items":[{"kind":"GPUQuotaPolicy","apiVersion":"platform.lkhun9311.github.io/v1","metadata":{"name":"p"},"spec":{"tenant":"team-a","targetNamespace":"space-a"}}]}"""
            val namespace = """{"kind":"Namespace","apiVersion":"v1","metadata":{"name":"space-a","labels":{"platform.lkhun9311.github.io/tenant":"team-a"}}}"""
            val jobs = """{"kind":"MLTrainingJobList","apiVersion":"platform.lkhun9311.github.io/v1","metadata":{"continue":"more"},"items":[{"kind":"MLTrainingJob","apiVersion":"platform.lkhun9311.github.io/v1","metadata":{"name":"one"},"spec":{"gpuCount":1}}]}"""
            server.expect().get().withPath("/apis/platform.lkhun9311.github.io/v1/gpuquotapolicies").andReturn(200, policies).always()
            server.expect().get().withPath("/api/v1/namespaces/space-a").andReturn(200, namespace).always()
            server.expect().get().withPath("/apis/platform.lkhun9311.github.io/v1/namespaces/space-a/mltrainingjobs?limit=200").andReturn(200, jobs).always()
            against(server.url("/")) {
                val (status, body) = read("training-jobs")
                assertThat(status).isEqualTo(200)
                assertThat(body["truncated"].asBoolean()).isTrue()
            }
        } finally {
            server.destroy()
        }
    }

    private fun against(url: String, check: () -> Unit) {
        // The retries are the client's default, which the adapter has to turn off by itself.
        KubernetesClientBuilder().withConfig(ConfigBuilder().withMasterUrl(url).build()).build().use {
            compute.to = KubernetesTenantCompute(it)
            check()
        }
    }

    private fun assertUnavailable(route: String, code: String) {
        val started = System.nanoTime()
        val (status, body) = read(route)
        assertThat(status to body["code"].asText()).isEqualTo(503 to code)
        assertThat(body.has("items") || body.has("gpuLimit")).isFalse()
        assertThat(body.toString()).doesNotContain("127.0.0.1", "localhost", "Exception", "gpuquotapolicies")
        // The console's server gives up after 15 s, and would then name the wrong culprit.
        assertThat(Duration.ofNanos(System.nanoTime() - started)).isLessThan(Duration.ofSeconds(10))
    }

    @ParameterizedTest
    @ValueSource(strings = ["training-jobs", "queues", "quota"])
    fun aClusterThatDoesNotAnswerOrRefusesIsNamed(route: String) {
        // The backlog takes the connection and nobody ever reads it.
        ServerSocket(0).use { silent -> against("http://127.0.0.1:${silent.localPort}") { assertUnavailable(route, "cluster_unreachable") } }
        for ((answer, code) in mapOf(403 to "compute_unreadable", 500 to "cluster_unreachable")) {
            val server = KubernetesMockServer(false)
            server.init()
            try {
                server.expect().get().withPath("/apis/platform.lkhun9311.github.io/v1/gpuquotapolicies")
                    .andReturn(answer, """{"kind":"Status","message":"gpuquotapolicies is forbidden","code":$answer}""").always()
                against(server.url("/")) { assertUnavailable(route, code) }
            } finally {
                server.destroy()
            }
        }
    }
}
