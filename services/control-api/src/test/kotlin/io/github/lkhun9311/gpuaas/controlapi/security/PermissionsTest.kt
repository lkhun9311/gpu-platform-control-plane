package io.github.lkhun9311.gpuaas.controlapi.security

import io.github.lkhun9311.gpuaas.controlapi.PostgresTest
import io.github.lkhun9311.gpuaas.controlapi.config.Role
import io.github.lkhun9311.gpuaas.controlapi.grpc.GrpcServices
import io.github.lkhun9311.gpuaas.controlapi.grpc.InProcessGrpc
import io.github.lkhun9311.gpuaas.controlapi.grpc.signedIn
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.UsageServiceGrpcKt.UsageServiceCoroutineStub
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.getTenantUsageRequest
import io.github.lkhun9311.gpuaas.controlapi.security.Permissions.Resource
import io.github.lkhun9311.gpuaas.controlapi.security.Permissions.Verb
import io.github.lkhun9311.gpuaas.controlapi.tenant.TenantService
import io.grpc.Status
import io.grpc.StatusException
import kotlinx.coroutines.runBlocking
import org.assertj.core.api.Assertions.assertThat
import org.junit.jupiter.api.BeforeEach
import org.junit.jupiter.api.Test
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
 * REST and gRPC ask one [Permissions], and no answer from it is a refusal: what #1091 replaces it on.
 *
 * Mutations that turn this red: let Access allow when the question fails, or decide either front end's permission
 * without asking.
 */
@AutoConfigureMockMvc
@Import(PermissionsTest.Answers::class)
class PermissionsTest : PostgresTest() {

    /** Answers what a test says, and keeps what it was asked. */
    class Scripted : Permissions {
        val asked = mutableListOf<List<Any?>>()
        var answer: () -> Boolean = { false }

        override fun allows(caller: Caller, verb: Verb, resource: Resource, tenant: String?): Boolean {
            asked += listOf(verb, resource, tenant)
            return answer()
        }
    }

    @TestConfiguration(proxyBeanMethods = false)
    class Answers {
        @Bean
        @Primary
        fun scripted() = Scripted()
    }

    @Autowired lateinit var permissions: Scripted
    @Autowired lateinit var grpc: GrpcServices
    @Autowired lateinit var mvc: MockMvc
    @Autowired lateinit var tenants: TenantService
    @Autowired lateinit var tx: TransactionTemplate

    @BeforeEach
    fun tenant() {
        if (tenants.find("team-a").isEmpty) {
            tx.executeWithoutResult { tenants.create(Caller("root", null, Role.ADMIN, null), "team-a", "team-a") }
        }
        permissions.asked.clear()
    }

    private fun rest(): Int =
        mvc.perform(get("/api/v1/tenants/team-a/usage").with(httpBasic("root", "root-pw"))).andReturn().response.status

    private fun rpc(): Status.Code = InProcessGrpc(grpc).use { server ->
        try {
            runBlocking {
                UsageServiceCoroutineStub(server.channel).getTenantUsage(getTenantUsageRequest { tenantId = "team-a" }, signedIn("root"))
            }
            Status.Code.OK
        } catch (e: StatusException) {
            e.status.code
        }
    }

    @Test
    fun restAndGrpcAskTheSameQuestionAndDoWhatItIsAnswered() {
        permissions.answer = { true }
        assertThat(rest()).isEqualTo(200)
        assertThat(rpc()).isEqualTo(Status.Code.OK)
        // An administrator by role is refused too, so nothing decides beside the answer.
        permissions.answer = { false }
        assertThat(rest()).isEqualTo(403)
        assertThat(rpc()).isEqualTo(Status.Code.PERMISSION_DENIED)
        // Who may read comes first, and then whether the answer goes out whole; a refused call asks only the first.
        val mayRead = listOf(Verb.GET, Resource.USAGE, "team-a")
        val whole = listOf(Verb.GET, Resource.USAGE, null)
        assertThat(permissions.asked).containsExactly(mayRead, whole, mayRead, whole, mayRead, mayRead)
    }

    @Test
    fun noAnswerIsARefusal() {
        permissions.answer = { throw IllegalStateException("the API server does not answer") }
        assertThat(rest()).isEqualTo(403)
        assertThat(rpc()).isEqualTo(Status.Code.PERMISSION_DENIED)
        assertThat(permissions.asked).hasSize(2)
    }
}
