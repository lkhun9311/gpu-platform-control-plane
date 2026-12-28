package io.github.lkhun9311.gpuaas.controlapi.security

import com.nimbusds.jwt.JWTClaimsSet
import io.github.lkhun9311.gpuaas.controlapi.PostgresTest
import io.github.lkhun9311.gpuaas.controlapi.config.Role
import io.github.lkhun9311.gpuaas.controlapi.tenant.TenantService
import java.time.Duration
import java.time.Instant
import java.util.Date
import org.assertj.core.api.Assertions.assertThat
import org.junit.jupiter.api.BeforeEach
import org.junit.jupiter.api.Test
import org.junit.jupiter.api.extension.ExtendWith
import org.springframework.beans.factory.annotation.Autowired
import org.springframework.boot.test.autoconfigure.web.servlet.AutoConfigureMockMvc
import org.springframework.boot.test.system.CapturedOutput
import org.springframework.boot.test.system.OutputCaptureExtension
import org.springframework.test.web.servlet.MockMvc
import org.springframework.test.web.servlet.request.MockMvcRequestBuilders.get
import org.springframework.test.web.servlet.request.MockMvcRequestBuilders.post
import org.springframework.transaction.support.TransactionTemplate

/**
 * A person's sign-in token on the REST port.
 *
 * Each refusal is of a token that differs in one thing from one that is served, so what refuses it is that thing.
 *
 * Mutation that turns this red: accept every kind of issuer in [PersonTokenFilter], or answer 200 for an unbound person.
 */
@AutoConfigureMockMvc
@ExtendWith(OutputCaptureExtension::class)
class PersonSignInTest : PostgresTest() {

    @Autowired lateinit var mvc: MockMvc
    @Autowired lateinit var tenants: TenantService
    @Autowired lateinit var tx: TransactionTemplate

    @BeforeEach
    fun tenants() {
        val root = Caller("root", null, Role.ADMIN, null)
        for (t in listOf("team-a", "team-b")) {
            if (tenants.find(t).isEmpty) tx.executeWithoutResult { tenants.create(root, t, t) }
        }
    }

    private fun answer(path: String, token: String): Pair<Int, String> =
        mvc.perform(get(path).header("Authorization", "Bearer $token")).andReturn().response
            .let { it.status to it.contentAsString }

    private fun spoiled(change: JWTClaimsSet.Builder.() -> Unit): Int {
        assertThat(answer("/api/v1/me", TestIssuer.person()).first).describedAs("the unspoiled token").isEqualTo(200)
        return answer("/api/v1/me", TestIssuer.person(change)).first
    }

    private val admin get() = TestIssuer.person { subject(TestIssuer.PERSON_ADMIN) }

    @Test
    fun aPersonActsOnTheTenantItIsBoundToAndOnNoOther() {
        assertThat(answer("/api/v1/me", TestIssuer.person())).isEqualTo(200 to """{"admin":false,"tenant":"team-a","chat":false}""")
        assertThat(answer("/api/v1/tenants/team-a/usage", TestIssuer.person()).first).isEqualTo(200)
        assertThat(answer("/api/v1/tenants/team-b/usage", TestIssuer.person()).first).isEqualTo(403)
        assertThat(answer("/api/v1/tenants", TestIssuer.person()).second).contains("team-a").doesNotContain("team-b")
    }

    @Test
    fun anAdministratorSeesEveryTenant() {
        assertThat(answer("/api/v1/me", admin)).isEqualTo(200 to """{"admin":true,"tenant":null,"chat":false}""")
        assertThat(answer("/api/v1/tenants", admin).second).contains("team-a", "team-b")
    }

    @Test
    fun aPersonNobodyHasBoundIsRefusedAndNotTakenForUnproven() {
        assertThat(spoiled { subject("100000000000000000009") }).isEqualTo(403)
        // The bound person's own address does not help, because an address can pass to someone else.
        assertThat(spoiled { subject("100000000000000000009").claim("email", "pat@people.test").claim("role", "ADMIN") })
            .isEqualTo(403)
    }

    @Test
    fun aClaimInTheTokenRaisesNobody() {
        val token = TestIssuer.person { claim("role", "ADMIN").claim("admin", true).claim("tenant", "team-b") }
        assertThat(answer("/api/v1/me", token)).isEqualTo(200 to """{"admin":false,"tenant":"team-a","chat":false}""")
    }

    @Test
    fun aTokenThatProvesNobodyIsUnauthenticated() {
        assertThat(spoiled { audience("another-client") }).isEqualTo(401)
        val old = Date.from(Instant.now().minus(Duration.ofMinutes(5)))
        assertThat(spoiled { expirationTime(old) }).isEqualTo(401)
        val (head, claims, signature) = TestIssuer.person().split(".")
        val altered = signature.replaceFirstChar { if (it == 'A') 'B' else 'A' }
        assertThat(answer("/api/v1/me", "$head.$claims.$altered").first).isEqualTo(401)
        assertThat(answer("/api/v1/me", "not-a-token").first).isEqualTo(401)
    }

    /** A token of several recipients, or one made for another client, can be presented here by whoever else got it. */
    @Test
    fun aTokenIsTakenFromTheConsolesClientOnly() {
        val shared = listOf("another-client", TestIssuer.PEOPLE_AUDIENCE)
        assertThat(spoiled { audience(shared) }).describedAs("several audiences").isEqualTo(401)
        assertThat(spoiled { audience(shared).claim("azp", "another-client") }).isEqualTo(401)
        assertThat(spoiled { claim("azp", "another-client") }).describedAs("made for another client").isEqualTo(401)
        assertThat(spoiled { claim("azp", 7) }).describedAs("an azp that is no client ID").isEqualTo(401)
        assertThat(spoiled { audience(shared).claim("azp", TestIssuer.PEOPLE_AUDIENCE) }).isEqualTo(200)
        assertThat(spoiled { claim("azp", TestIssuer.PEOPLE_AUDIENCE) }).isEqualTo(200)
    }

    /** REST issues keys and gRPC does not, so the release pipeline's token must not work here. */
    @Test
    fun aPipelineAndAWorkloadAreNoCallersOfThisPort() {
        assertThat(answer("/api/v1/me", TestIssuer.person()).first).isEqualTo(200)
        for (token in listOf(TestIssuer.pipeline(), TestIssuer.token("alice"))) {
            assertThat(answer("/api/v1/me", token).first).isEqualTo(401)
            val issue = mvc.perform(post("/api/v1/tenants/team-a/keys").header("Authorization", "Bearer $token"))
            assertThat(issue.andReturn().response.status).isEqualTo(401)
        }
    }

    @Test
    fun noTokenAndNoPersonReachesTheLog(output: CapturedOutput) {
        val unbound = TestIssuer.person { subject("100000000000000000009") }
        val foreign = TestIssuer.person { audience("another-client") }
        assertThat(answer("/api/v1/me", unbound).first).isEqualTo(403)
        assertThat(answer("/api/v1/me", foreign).first).isEqualTo(401)
        assertThat(output.all).contains("is bound to no caller", "a REST request was refused")
            .doesNotContain(unbound, foreign, "100000000000000000009", TestIssuer.PERSON, "pat@people.test")
    }
}
