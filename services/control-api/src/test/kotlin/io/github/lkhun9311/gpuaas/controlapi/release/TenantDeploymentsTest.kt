package io.github.lkhun9311.gpuaas.controlapi.release

import com.fasterxml.jackson.databind.JsonNode
import com.fasterxml.jackson.databind.ObjectMapper
import io.fabric8.kubernetes.api.model.GenericKubernetesResource
import io.fabric8.kubernetes.client.ConfigBuilder
import io.fabric8.kubernetes.client.KubernetesClient
import io.fabric8.kubernetes.client.KubernetesClientBuilder
import io.fabric8.kubernetes.client.server.mock.EnableKubernetesMockClient
import io.fabric8.kubernetes.client.server.mock.KubernetesMockServer
import io.github.lkhun9311.gpuaas.controlapi.PostgresTest
import io.github.lkhun9311.gpuaas.controlapi.compute.TenantComputeTest
import io.github.lkhun9311.gpuaas.controlapi.config.Role
import io.github.lkhun9311.gpuaas.controlapi.release.grpc.ReleaseCluster
import io.github.lkhun9311.gpuaas.controlapi.release.kubernetes.GPU_QUOTA_POLICIES
import io.github.lkhun9311.gpuaas.controlapi.release.kubernetes.KubernetesTenantDeployments
import io.github.lkhun9311.gpuaas.controlapi.release.port.TenantDeployments
import io.github.lkhun9311.gpuaas.controlapi.release.port.TenantNamespaces
import io.github.lkhun9311.gpuaas.controlapi.security.Caller
import io.github.lkhun9311.gpuaas.controlapi.tenant.TenantService
import java.net.ServerSocket
import java.time.Duration
import org.assertj.core.api.Assertions.assertThat
import org.junit.jupiter.api.BeforeEach
import org.junit.jupiter.api.Test
import org.junit.jupiter.params.ParameterizedTest
import org.junit.jupiter.params.provider.ValueSource
import org.springframework.beans.factory.annotation.Autowired
import org.springframework.boot.test.autoconfigure.web.servlet.AutoConfigureMockMvc
import org.springframework.boot.test.context.TestConfiguration
import org.springframework.context.annotation.Bean
import org.springframework.context.annotation.Import
import org.springframework.context.annotation.Primary
import org.springframework.security.test.web.servlet.request.SecurityMockMvcRequestPostProcessors.httpBasic
import org.springframework.test.web.servlet.MockMvc
import org.springframework.test.web.servlet.request.MockMvcRequestBuilders.get
import org.springframework.transaction.support.TransactionTemplate

/**
 * A tenant's people read their own deployments over REST, in words that name nobody else.
 * The apiserver is fabric8's stand-in.
 *
 * Mutations that turn this red: ask canReadDeployments about no tenant; drop the label check from
 * OwnNamespace.own, or its second call; answer an outage with an empty list.
 */
@AutoConfigureMockMvc
@EnableKubernetesMockClient(crud = true)
@Import(TenantDeploymentsTest.Cluster::class)
class TenantDeploymentsTest : PostgresTest() {

    /** The cluster each test sets up, because the application's own client is made before the test's apiserver. */
    class Switch : TenantDeployments {
        lateinit var to: TenantDeployments
        override fun namespaces(): TenantNamespaces = to.namespaces()
        override fun `in`(namespace: String): List<ObservedDeployment> = to.`in`(namespace)
    }

    /** TenantComputeTest uses it too, because a configuration of its own would be one more application in the test's heap. */
    @TestConfiguration(proxyBeanMethods = false)
    class Cluster {
        @Bean
        @Primary
        fun switched() = Switch()

        @Bean
        @Primary
        fun switchedCompute() = TenantComputeTest.Switch()
    }

    @Autowired lateinit var mvc: MockMvc
    @Autowired lateinit var tenants: TenantService
    @Autowired lateinit var tx: TransactionTemplate
    @Autowired lateinit var json: ObjectMapper
    @Autowired lateinit var deployments: Switch

    lateinit var client: KubernetesClient
    private val cluster by lazy { ReleaseCluster(client) }

    @BeforeEach
    fun start() {
        val root = Caller("root", null, Role.ADMIN, null)
        for (t in listOf("team-a", "team-b").filter { tenants.find(it).isEmpty }) {
            tx.executeWithoutResult { tenants.create(root, t, t) }
        }
        deployments.to = KubernetesTenantDeployments(client)
    }

    private fun bothTenants() {
        cluster.tenant("team-a", "serving-a")
        cluster.tenant("team-b", "serving-b")
    }

    private fun read(user: String = "victor", tenant: String = "team-a"): Pair<Int, JsonNode> {
        val res = mvc.perform(get("/api/v1/tenants/$tenant/deployments").with(httpBasic(user, "$user-pw"))).andReturn().response
        return res.status to json.readTree(res.contentAsString.ifEmpty { "null" })
    }

    private fun names(body: JsonNode) = body["items"].map { it["name"].asText() }

    @ParameterizedTest
    @ValueSource(strings = ["alice", "victor", "root"])
    fun aTenantsPeopleAndAnAdministratorReadItsDeployments(user: String) {
        bothTenants()
        cluster.deployment("chat", "serving-a")
        cluster.deployment("theirs", "serving-b")
        val (status, body) = read(user)
        assertThat(status).isEqualTo(200)
        assertThat(names(body)).containsExactly("chat")
        assertThat(body.at("/items/0/state").asText()).isEqualTo("READY")
        assertThat(body.at("/items/0/reason").isNull).isTrue()
        assertThat(body.at("/items/0/changedAt").asText()).startsWith("2026-12-22T00:00:00")
    }

    @Test
    fun anAdministratorIsToldThatATenantDoesNotExist() {
        assertThat(read("root", "no-such-tenant").first).isEqualTo(404)
    }

    /** Every text of the object that the answer does not need names something the tenant must not read. */
    @Test
    fun noAnswerNamesAnotherTenantANamespaceANodeOrAnInternalError() {
        bothTenants()
        cluster.deployment("chat", "serving-a", image = "registry.internal/engine:v1")
        cluster.edit("chat") {
            it.metadata.annotations = mutableMapOf("note" to "moved from serving-b")
            it.additionalProperties["status"] = mapOf(
                "phase" to "Pending", "observedGeneration" to it.metadata.generation, "readyReplicas" to 0, "url" to "http://chat.serving-a.svc",
                "conditions" to listOf("Available", "CapacityBlocked", "EngineOnSilentNode").map { type ->
                    mapOf(
                        "type" to type, "status" to if (type == "Available") "False" else "True",
                        "reason" to if (type == "Available") "CapacityBlocked" else "NoSpareGPU",
                        "message" to "node-7 is held by team-b: Post https://apiserver.internal:6443: dial tcp", "observedGeneration" to it.metadata.generation,
                    )
                },
            )
        }
        val (_, body) = read()
        val item = body["items"].single()
        assertThat(item.fieldNames().asSequence().toList())
            .containsExactlyInAnyOrder("name", "model", "state", "readyReplicas", "desiredReplicas", "changedAt", "reason")
        assertThat(item["state"].asText() to item.at("/reason/code").asText()).isEqualTo("WAITING" to "NO_FREE_GPU")
        assertThat(item.at("/reason/action").asText()).isNotBlank()
        assertThat(body.toString()).doesNotContain("team-", "serving", "node-7", "apiserver", "registry", "stub://", "CapacityBlocked")
    }

    /** A different answer for each would tell a tenant that somebody else holds the namespace. */
    @Test
    fun aTenantWithoutANamespaceOfItsOwnGetsOneAnswerWhateverTheCause() {
        val none = read()
        assertThat(none.first).isEqualTo(404)
        assertThat(none.second["code"].asText()).isEqualTo("no_namespace")
        val policy = GenericKubernetesResource().apply {
            apiVersion = "platform.lkhun9311.github.io/v1"
            kind = "GPUQuotaPolicy"
            metadata = io.fabric8.kubernetes.api.model.ObjectMetaBuilder().withName("team-a").build()
            additionalProperties["spec"] = mapOf("tenant" to "team-a", "targetNamespace" to "serving-b")
        }
        client.genericKubernetesResources(GPU_QUOTA_POLICIES).resource(policy).create()
        assertThat(read()).describedAs("the namespace does not exist").isEqualTo(none)
        cluster.tenant("team-b", "serving-b")
        cluster.deployment("theirs", "serving-b")
        assertThat(read()).describedAs("the namespace is another tenant's").isEqualTo(none)
    }

    @Test
    fun aNamespaceThatChangesHandsWhileItIsReadShowsNothingOfIt() {
        bothTenants()
        cluster.deployment("chat", "serving-a")
        val real = deployments.to
        deployments.to = object : TenantDeployments by real {
            override fun `in`(namespace: String): List<ObservedDeployment> = real.`in`(namespace).also {
                client.namespaces().withName(namespace).edit { n ->
                    n.apply { metadata.labels = mapOf("platform.lkhun9311.github.io/tenant" to "team-b") }
                }
            }
        }
        val (status, body) = read()
        assertThat(status).isEqualTo(404)
        assertThat(body.toString()).doesNotContain("chat")
    }

    @Test
    fun twoDeploymentsOfOneModelAreTwoAndADeletedOneIsGone() {
        bothTenants()
        assertThat(names(read().second)).isEmpty()
        cluster.deployment("chat-b", "serving-a")
        cluster.deployment("chat-a", "serving-a")
        val (_, both) = read()
        assertThat(names(both)).containsExactly("chat-a", "chat-b")
        assertThat(both["items"].map { it["model"].asText() }.toSet()).containsExactly("chat")
        cluster.delete("chat-a", "serving-a")
        assertThat(names(read().second)).containsExactly("chat-b")
    }

    @Test
    fun aDeploymentBeingDeletedIsNotCalledReady() {
        bothTenants()
        cluster.deployment("chat", "serving-a")
        cluster.edit("chat") { it.metadata.finalizers = listOf("example.com/hold") }
        cluster.delete("chat")
        assertThat(read().second.at("/items/0/state").asText()).isEqualTo("REMOVING")
    }

    @Test
    fun aNamespaceBeingDeletedTakesItsDeploymentsWithIt() {
        bothTenants()
        cluster.deployment("chat", "serving-a")
        client.namespaces().withName("serving-a").edit { n ->
            n.apply { status = io.fabric8.kubernetes.api.model.NamespaceStatusBuilder().withPhase("Terminating").build() }
        }
        assertThat(read().second.at("/items/0/state").asText()).isEqualTo("REMOVING")
    }

    @Test
    fun aTargetSetByAnAutoscalerIsNotGuessedAndAnEarlierVersionIsSaidToAnswer() {
        bothTenants()
        cluster.deployment("chat", "serving-a")
        cluster.editSpec("chat") { it["replicasOwner"] = "External" }
        val (_, body) = read()
        assertThat(body.at("/items/0/desiredReplicas").isNull).isTrue()
        assertThat(body.at("/items/0/reason/code").asText()).isEqualTo("CHANGE_NOT_PICKED_UP")
        assertThat(body.at("/items/0/reason/message").asText()).endsWith("One replica can answer meanwhile.")
    }

    private fun against(url: String, check: () -> Unit) {
        // The retries are the client's default, which the adapter has to turn off by itself.
        KubernetesClientBuilder().withConfig(ConfigBuilder().withMasterUrl(url).build()).build().use {
            deployments.to = KubernetesTenantDeployments(it)
            check()
        }
    }

    private fun assertUnavailable(code: String) {
        val started = System.nanoTime()
        val (status, body) = read()
        assertThat(status).isEqualTo(503)
        assertThat(body["code"].asText()).isEqualTo(code)
        assertThat(body.has("items")).isFalse()
        assertThat(body.toString()).doesNotContain("127.0.0.1", "localhost", "Exception", "gpuquotapolicies")
        // The console's server gives up after 15 s, and would then name the wrong culprit.
        assertThat(Duration.ofNanos(System.nanoTime() - started)).isLessThan(Duration.ofSeconds(10))
    }

    @Test
    fun aClusterThatRefusesConnectionsIsNotAnEmptyList() {
        val port = ServerSocket(0).use { it.localPort }
        against("http://127.0.0.1:$port") { assertUnavailable("cluster_unreachable") }
    }

    @Test
    fun aClusterThatNeverAnswersIsGivenUpOnInTime() {
        // The backlog takes the connection and nobody ever reads it.
        ServerSocket(0).use { silent -> against("http://127.0.0.1:${silent.localPort}") { assertUnavailable("cluster_unreachable") } }
    }

    @ParameterizedTest
    @ValueSource(ints = [403, 500])
    fun aRefusalOfThisServiceIsToldFromAnOutage(answer: Int) {
        val server = KubernetesMockServer(false)
        server.init()
        try {
            server.expect().get().withPath("/apis/platform.lkhun9311.github.io/v1/gpuquotapolicies")
                .andReturn(answer, """{"kind":"Status","message":"gpuquotapolicies is forbidden","code":$answer}""").always()
            against(server.url("/")) { assertUnavailable(if (answer == 403) "deployments_unreadable" else "cluster_unreachable") }
        } finally {
            server.destroy()
        }
    }
}
