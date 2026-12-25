package io.github.lkhun9311.gpuaas.controlapi.grpc

import com.nimbusds.jose.JWSAlgorithm
import com.nimbusds.jose.JWSHeader
import com.nimbusds.jose.crypto.MACSigner
import com.nimbusds.jose.crypto.RSASSASigner
import com.nimbusds.jwt.JWTClaimsSet
import com.nimbusds.jwt.PlainJWT
import com.nimbusds.jwt.SignedJWT
import io.fabric8.kubernetes.client.KubernetesClient
import io.fabric8.kubernetes.client.server.mock.EnableKubernetesMockClient
import io.github.lkhun9311.gpuaas.controlapi.PostgresTest
import io.github.lkhun9311.gpuaas.controlapi.config.CallerKind
import io.github.lkhun9311.gpuaas.controlapi.config.Role
import io.github.lkhun9311.gpuaas.controlapi.config.TokenProperties
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.ModelReleaseServiceGrpcKt.ModelReleaseServiceCoroutineStub
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.Release
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.UsageServiceGrpcKt.UsageServiceCoroutineStub
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.createReleaseRequest
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.deploymentRef
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.getTenantUsageRequest
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.releaseSpec
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.streamRolloutRequest
import io.github.lkhun9311.gpuaas.controlapi.release.ModelReleaseService
import io.github.lkhun9311.gpuaas.controlapi.release.ReleaseAttempt
import io.github.lkhun9311.gpuaas.controlapi.release.grpc.EveryReplicaServes
import io.github.lkhun9311.gpuaas.controlapi.release.grpc.ModelReleaseGrpcService
import io.github.lkhun9311.gpuaas.controlapi.release.grpc.ReleaseCluster
import io.github.lkhun9311.gpuaas.controlapi.release.kubernetes.KubernetesInferenceDeployments
import io.github.lkhun9311.gpuaas.controlapi.release.kubernetes.KubernetesTenantNamespaces
import io.github.lkhun9311.gpuaas.controlapi.release.port.ReleaseJournal
import io.github.lkhun9311.gpuaas.controlapi.security.Caller
import io.github.lkhun9311.gpuaas.controlapi.security.TestAccess
import io.github.lkhun9311.gpuaas.controlapi.security.TestIssuer
import io.github.lkhun9311.gpuaas.controlapi.security.TestIssuer.bearer
import io.github.lkhun9311.gpuaas.controlapi.security.TokenCallers
import io.github.lkhun9311.gpuaas.controlapi.tenant.TenantService
import io.grpc.Metadata
import io.grpc.Status
import io.grpc.StatusException
import java.nio.file.Files
import java.time.Duration
import java.time.Instant
import java.util.Base64
import java.util.Date
import kotlinx.coroutines.flow.toList
import kotlinx.coroutines.runBlocking
import org.assertj.core.api.Assertions.assertThat
import org.junit.jupiter.api.AfterEach
import org.junit.jupiter.api.BeforeEach
import org.junit.jupiter.api.Test
import org.junit.jupiter.api.extension.ExtendWith
import org.springframework.beans.factory.annotation.Autowired
import org.springframework.boot.test.system.CapturedOutput
import org.springframework.boot.test.system.OutputCaptureExtension
import org.springframework.jdbc.core.simple.JdbcClient
import org.springframework.security.core.userdetails.UserDetailsService
import org.springframework.security.crypto.password.PasswordEncoder
import org.springframework.transaction.support.TransactionTemplate

/**
 * Calls carrying signed tokens, against the production interceptor and the permissions behind it.
 *
 * Mutations that turn this red: widen the clock skew of TokenCallers past the token's age, drop its validator of the
 * expiry's presence or of the audience, skip the signature, or skip the bound claims.
 * The issuer is checked before and after the signature, so only dropping both checks turns this red.
 * Adding HS256 to the algorithms does not, because the key set holds no symmetric key to verify with.
 */
@EnableKubernetesMockClient(crud = true)
@ExtendWith(OutputCaptureExtension::class)
class GrpcTokenTest : PostgresTest() {

    @Autowired lateinit var production: GrpcServices
    @Autowired lateinit var journal: ReleaseJournal
    @Autowired lateinit var tokens: TokenCallers
    @Autowired lateinit var users: UserDetailsService
    @Autowired lateinit var encoder: PasswordEncoder
    @Autowired lateinit var tenants: TenantService
    @Autowired lateinit var tx: TransactionTemplate
    @Autowired lateinit var jdbc: JdbcClient

    lateinit var client: KubernetesClient

    private lateinit var cluster: ReleaseCluster
    private lateinit var server: InProcessGrpc

    @BeforeEach
    fun start() {
        for (t in listOf("team-a", "team-b")) {
            if (tenants.find(t).isEmpty) {
                tx.executeWithoutResult { tenants.create(Caller("root", null, Role.ADMIN, null), t, t) }
            }
        }
        cluster = ReleaseCluster(client)
        cluster.tenant()
        cluster.tenant("team-b", "serving-b")
        cluster.deployment()
        cluster.deployment(namespace = "serving-b")
        val releases = ModelReleaseService(KubernetesInferenceDeployments(client), KubernetesTenantNamespaces(client), journal, TestAccess.byRole())
        val service = ModelReleaseGrpcService(
            releases, EveryReplicaServes, journal, ClusterCalls(Duration.ofSeconds(5)), Duration.ofSeconds(20), Duration.ofMillis(20), Duration.ofMillis(20),
        )
        // The usage service is the production one; the release service is rebuilt over the mock apiserver.
        val usage = production.services.filter { it !is ModelReleaseGrpcService }
        server = InProcessGrpc(GrpcServices(usage + service, production.auth))
    }

    @AfterEach
    fun stop() = server.close()

    private fun usage(headers: Metadata, tenant: String = "team-a", on: InProcessGrpc = server): Status = try {
        runBlocking { UsageServiceCoroutineStub(on.channel).getTenantUsage(getTenantUsageRequest { tenantId = tenant }, headers) }
        Status.OK
    } catch (e: StatusException) {
        e.status
    }

    private fun release(headers: Metadata, namespace: String, id: String = "r2"): Release = runBlocking {
        ModelReleaseServiceCoroutineStub(server.channel).createRelease(
            createReleaseRequest {
                deployment = deploymentRef {
                    this.namespace = namespace
                    name = "chat"
                }
                release = releaseSpec {
                    releaseId = id
                    storageUri = "stub://chat/$id"
                }
            },
            headers,
        )
    }

    /** Alice's good token with one claim changed. */
    private fun spoiled(change: JWTClaimsSet.Builder.() -> Unit): String =
        TestIssuer.sign(TestIssuer.claims("alice").apply(change).build())

    /**
     * The token is refused, and the same caller's good one is served beside it, so the refusal is the token's fault and
     * not that of a port that refuses everything.
     */
    private fun assertUnauthenticated(what: String, token: String) {
        assertCode(usage(bearer(TestIssuer.token("alice"))), Status.Code.OK)
        val refused = usage(bearer(token))
        assertThat(refused.code).describedAs("$what: $refused").isEqualTo(Status.Code.UNAUTHENTICATED)
        assertThat(refused.description).isEqualTo("a valid bearer token is required")
    }

    @Test
    fun aTokenIsServedAsTheTenantItsSubjectIsBoundTo() {
        val alice = bearer(TestIssuer.token("alice"))
        assertCode(usage(alice), Status.Code.OK)
        assertCode(usage(alice, "team-b"), Status.Code.PERMISSION_DENIED)
        assertCode(usage(bearer(TestIssuer.token("bob")), "team-b"), Status.Code.OK)
        assertCode(usage(bearer(TestIssuer.token("bob"))), Status.Code.PERMISSION_DENIED)
    }

    @Test
    fun anUnsignedTokenIsUnauthenticated() {
        assertUnauthenticated("alg none", PlainJWT(TestIssuer.claims("alice").build()).serialize())
        val signed = TestIssuer.token("alice")
        assertUnauthenticated("signature cut off", signed.substringBeforeLast('.') + ".")
        assertUnauthenticated("not a token", "alice")
        assertUnauthenticated("empty", "")
    }

    @Test
    fun aTokenSignedByAnyoneElseIsUnauthenticated() {
        // The same key ID, so only the signature tells them apart.
        assertUnauthenticated("another key", TestIssuer.sign(TestIssuer.claims("alice").build(), TestIssuer.key("k1")))
        assertUnauthenticated("an unknown key ID", TestIssuer.sign(TestIssuer.claims("alice").build(), TestIssuer.key("k9")))
        // The public key is no secret, so a token it "signs" symmetrically must not verify with it.
        val hmac = SignedJWT(JWSHeader.Builder(JWSAlgorithm.HS256).keyID("k1").build(), TestIssuer.claims("alice").build())
        hmac.sign(MACSigner(TestIssuer.KEY.toRSAPublicKey().encoded))
        // The issuer's own key under an algorithm this API does not list, so the token does not get to choose one.
        val rs512 = SignedJWT(JWSHeader.Builder(JWSAlgorithm.RS512).keyID("k1").build(), TestIssuer.claims("alice").build())
        rs512.sign(RSASSASigner(TestIssuer.KEY))
        assertUnauthenticated("RS512 with the issuer's key", rs512.serialize())
        assertUnauthenticated("HS256 with the public key", hmac.serialize())
        val claims = spoiled { subject(TestIssuer.subject("root")) }.split(".")[1]
        val parts = TestIssuer.token("alice").split(".")
        assertUnauthenticated("claims replaced after signing", "${parts[0]}.$claims.${parts[2]}")
    }

    @Test
    fun anExpiredTokenIsUnauthenticated() {
        val now = Instant.now()
        assertUnauthenticated("expired a minute ago", spoiled { expirationTime(Date.from(now.minusSeconds(60))) })
        assertUnauthenticated("no expiry", spoiled { expirationTime(null) })
        assertUnauthenticated("not valid yet", spoiled { notBeforeTime(Date.from(now.plusSeconds(120))) })
    }

    /** The two clocks may disagree by 30 s and no more, whichever of them is ahead. */
    @Test
    fun theClocksMayDifferByTheSkewAndNoMore() {
        fun at(seconds: Long) = Date.from(Instant.now().plusSeconds(seconds))
        assertCode(usage(bearer(spoiled { expirationTime(at(-20)) })), Status.Code.OK)
        assertUnauthenticated("expired past the skew", spoiled { expirationTime(at(-32)) })
        assertCode(usage(bearer(spoiled { notBeforeTime(at(28)) })), Status.Code.OK)
        assertUnauthenticated("valid only after the skew", spoiled { notBeforeTime(at(40)) })
    }

    @Test
    fun aTokenOfAnotherIssuerIsUnauthenticated() {
        assertUnauthenticated("another issuer", spoiled { issuer("https://elsewhere.test") })
        assertUnauthenticated("no issuer", spoiled { issuer(null) })
    }

    @Test
    fun aTokenForAnotherAudienceIsUnauthenticated() {
        assertUnauthenticated("another audience", spoiled { audience("https://kubernetes.default.svc") })
        assertUnauthenticated("no audience", spoiled { audience(null as String?) })
        assertCode(usage(bearer(spoiled { audience(listOf("other", TestIssuer.AUDIENCE)) })), Status.Code.OK)
    }

    /** The identity is proven and means nothing here, which is a missing permission and not a bad token. */
    @Test
    fun aValidTokenBoundToNoCallerIsDenied() {
        assertCode(usage(bearer(TestIssuer.token("mallory"))), Status.Code.PERMISSION_DENIED)
        assertCode(usage(bearer(spoiled { subject(null) })), Status.Code.PERMISSION_DENIED)
    }

    /** A claim the token makes about its own tenant or role decides nothing. */
    @Test
    fun theTenantIsNeverReadFromTheToken() {
        val claiming = bearer(spoiled { claim("tenant", "team-b").claim("role", "ADMIN") })
        assertCode(usage(claiming, "team-b"), Status.Code.PERMISSION_DENIED)
        assertCode(usage(claiming), Status.Code.OK)
    }

    /** Everything another job on the same platform could be, each told apart from the bound one by a single claim. */
    @Test
    fun aPipelineIsServedOnlyForItsRepositoryEnvironmentAndBranch() {
        fun pipeline(change: JWTClaimsSet.Builder.() -> Unit = {}) = usage(bearer(TestIssuer.pipeline(change)))
        assertCode(pipeline(), Status.Code.OK)
        val others = mapOf<String, JWTClaimsSet.Builder.() -> Unit>(
            "another repository" to { subject("repo:example/other:environment:release") },
            "a longer repository name" to { subject("repo:example/models-fork:environment:release") },
            "another environment" to { subject("repo:example/models:environment:staging") },
            "no environment" to { subject("repo:example/models:ref:refs/heads/main") },
            "a pull request" to { subject("repo:example/models:pull_request") },
            "another branch in the same environment" to { claim("ref", "refs/heads/feature") },
            "no branch" to { claim("ref", null) },
            "a branch in a list" to { claim("ref", listOf("refs/heads/main")) },
            "a repository made anew under the old name" to { claim("repository_id", "2002") },
        )
        for ((what, change) in others) {
            val refused = pipeline(change)
            assertThat(refused.code).describedAs("$what: $refused").isEqualTo(Status.Code.PERMISSION_DENIED)
        }
    }

    @Test
    fun aServiceAccountOfAnotherNamespaceIsDenied() {
        val other = "system:serviceaccount:elsewhere:alice"
        assertCode(usage(bearer(spoiled { subject(other) })), Status.Code.PERMISSION_DENIED)
    }

    /** Each issuer vouches with its own key, for its own audience, and only for the callers listed under it. */
    @Test
    fun anIssuerCannotSpeakForAnothersCallers() {
        val alice = TestIssuer.subject("alice")
        assertCode(usage(bearer(TestIssuer.pipeline { subject(alice) })), Status.Code.PERMISSION_DENIED)
        assertCode(usage(bearer(TestIssuer.person { subject(alice) })), Status.Code.PERMISSION_DENIED)
        assertCode(usage(bearer(TestIssuer.person { subject(TestIssuer.PIPELINE).claim("ref", "refs/heads/main") })), Status.Code.PERMISSION_DENIED)
        assertUnauthenticated(
            "the cluster's name over the CI platform's key",
            TestIssuer.sign(TestIssuer.claims("alice").build(), TestIssuer.PIPELINE_KEY),
        )
        assertUnauthenticated("a person's token for the workloads' audience", TestIssuer.person { audience(TestIssuer.AUDIENCE) })
        assertUnauthenticated("a workload's token for the people's audience", spoiled { audience(TestIssuer.PEOPLE_AUDIENCE) })
    }

    @Test
    fun aPersonIsKnownBySubjectAndNeverByEmail() {
        assertCode(usage(bearer(TestIssuer.person())), Status.Code.OK)
        assertCode(usage(bearer(TestIssuer.person { claim("email", "someone.else@people.test") })), Status.Code.OK)
        // The same address under another account, which is what a recycled address is.
        assertCode(usage(bearer(TestIssuer.person { subject("100000000000000000002") })), Status.Code.PERMISSION_DENIED)
        assertCode(statusOf { release(bearer(TestIssuer.person()), "serving-a") }, Status.Code.PERMISSION_DENIED)
    }

    @Test
    fun billingReadsEveryTenantsUsageAndNothingElse() {
        val billing = bearer(TestIssuer.token("billing"))
        assertCode(usage(billing, "team-a"), Status.Code.OK)
        assertCode(usage(billing, "team-b"), Status.Code.OK)
        assertCode(statusOf { release(billing, "serving-a") }, Status.Code.PERMISSION_DENIED)
    }

    /** What a log keeps outlives the call, so it names a workload an operator must bind and never a person or a token. */
    @Test
    fun noTokenAndNoClaimThatNamesAPersonReachesTheLog(output: CapturedOutput) {
        val stranger = "100000000000000000002"
        val tokens = listOf(
            TestIssuer.person(),
            TestIssuer.person { subject(stranger) },
            TestIssuer.person { expirationTime(Date.from(Instant.now().minusSeconds(60))) },
            TestIssuer.person { audience("elsewhere") },
            TestIssuer.person().dropLast(8) + "AAAAAAAA",
            TestIssuer.pipeline { subject("repo:pat-example/models:environment:release").claim("actor", "pat-example") },
            TestIssuer.token("mallory"),
            "pat@people.test",
        )
        tokens.forEach { usage(bearer(it)) }
        journalFails { assertCode(statusOf { release(bearer(TestIssuer.person()), "serving-a") }, Status.Code.PERMISSION_DENIED) }
        // The refusals were logged, so the silence below is not that of a log nobody wrote.
        assertThat(output.all).contains(TestIssuer.subject("mallory")).contains("was not recorded")
        for (personal in listOf(TestIssuer.PERSON, stranger, "pat@people.test", "Pat Example", "pat-example")) {
            assertThat(output.all).doesNotContain(personal)
        }
        for (part in tokens.flatMap { it.split(".") }.filter { it.length > 20 }) {
            assertThat(output.all).doesNotContain(part)
        }
    }

    /** Runs [call] on a release service whose outcomes cannot be written, which it logs beside the caller it had. */
    /** The header is read before the signature is checked, so whoever can reach the port chooses what it says. */
    @Test
    fun aRefusedTokenCannotWriteALineOfItsOwnIntoTheLog(output: CapturedOutput) {
        val header = """{"alg":"RS256","kid":"k","typ":"x\r\nforged entry\u2028${"y".repeat(5_000)}"}"""
        val good = TestIssuer.token("alice").split(".")
        val token = Base64.getUrlEncoder().withoutPadding().encodeToString(header.toByteArray()) + ".${good[1]}.${good[2]}"

        assertUnauthenticated("a token whose header carries a line break", token)

        val lines = output.all.lines().filter { "forged entry" in it }
        assertThat(lines).hasSize(1)
        assertThat(lines.single()).contains("was refused").doesNotContain("\u2028").hasSizeLessThan(1_000)
    }

    private fun journalFails(call: () -> Unit) {
        val healthy = server
        val failing = object : ReleaseJournal by journal {
            override fun complete(attempt: ReleaseAttempt, code: String) = throw IllegalStateException("no database")
        }
        val releases = ModelReleaseService(
            KubernetesInferenceDeployments(client), KubernetesTenantNamespaces(client), failing, TestAccess.byRole(),
        )
        val service = ModelReleaseGrpcService(
            releases, EveryReplicaServes, failing, ClusterCalls(Duration.ofSeconds(5)), Duration.ofSeconds(20), Duration.ofMillis(20), Duration.ofMillis(20),
        )
        InProcessGrpc(GrpcServices(listOf(service), production.auth)).use {
            server = it
            try {
                call()
            } finally {
                server = healthy
            }
        }
    }

    @Test
    fun aTokenReleasesOnItsOwnTenantsDeployment() {
        val released = try {
            release(bearer(TestIssuer.token("alice")), "serving-a").current.releaseId
        } catch (e: StatusException) {
            e.status.toString()
        }
        assertThat(released).isEqualTo("r2")
        assertThat(cluster.serves(cluster.get(namespace = "serving-a"))).isEqualTo("stub://chat/r2")
        // The record names the identity behind the call and not a shared account.
        val actor = jdbc.sql("SELECT actor FROM audit_log WHERE action = 'release.outcome' ORDER BY id DESC LIMIT 1")
            .query(String::class.java).single()
        assertThat(actor).isEqualTo(TestIssuer.name("alice"))
    }

    @Test
    fun aTokenIsDeniedOnAnotherTenantsDeployment() {
        val alice = bearer(TestIssuer.token("alice"))
        assertCode(statusOf { release(alice, "serving-b") }, Status.Code.PERMISSION_DENIED)
        assertCode(
            statusOf {
                runBlocking {
                    ModelReleaseServiceCoroutineStub(server.channel).streamRollout(
                        streamRolloutRequest {
                            deployment = deploymentRef {
                                namespace = "serving-b"
                                name = "chat"
                            }
                        },
                        alice,
                    ).toList()
                }
            },
            Status.Code.PERMISSION_DENIED,
        )
        assertThat(cluster.serves(cluster.get(namespace = "serving-b"))).isEqualTo("stub://chat/r1")
        // Its own tenant's token releases there, so the refusal was the tenant's and not the namespace's.
        assertThat(release(bearer(TestIssuer.token("bob")), "serving-b").current.releaseId).isEqualTo("r2")
    }

    @Test
    fun aPasswordIsAcceptedOnlyWhenTheDevelopmentSettingIsOn() {
        val services = production.services
        val config = GrpcServerConfig()
        InProcessGrpc(GrpcServices(services, config.callAuth(GrpcProperties(), tokens, users, encoder))).use { byDefault ->
            assertCode(usage(basic("alice"), on = byDefault), Status.Code.UNAUTHENTICATED)
            assertCode(usage(bearer(TestIssuer.token("alice")), on = byDefault), Status.Code.OK)
        }
        InProcessGrpc(GrpcServices(services, config.callAuth(GrpcProperties(basicAuth = true, plaintext = true), tokens, users, encoder))).use { dev ->
            assertCode(usage(basic("alice"), on = dev), Status.Code.OK)
            assertCode(usage(basic("alice", "wrong"), on = dev), Status.Code.UNAUTHENTICATED)
        }
    }

    /** Nothing was learned about the caller, so it is told to come back and not that its token is bad. */
    @Test
    fun aCallWhoseIssuerKeysCannotBeReadIsUnavailable() {
        val keys = Files.createTempFile("keys", ".json").also { TestIssuer.publish(it, TestIssuer.KEY) }
        val issuer = TokenProperties.Issuer(
            TestIssuer.ISSUER, CallerKind.WORKLOAD, TestIssuer.AUDIENCE, null, keys.toString(),
            listOf(TokenProperties.TokenCaller(TestIssuer.subject("alice"), Role.TENANT_ADMIN, "team-a", null)),
        )
        val auth = CallAuthInterceptor(TokenCallers(TokenProperties(listOf(issuer))), null)
        InProcessGrpc(GrpcServices(production.services, auth)).use { on ->
            assertCode(usage(bearer(TestIssuer.token("alice")), on = on), Status.Code.OK)
            Files.delete(keys)
            assertCode(usage(bearer(TestIssuer.token("alice")), on = on), Status.Code.UNAVAILABLE)
        }
    }

    @Test
    fun aCallWithoutACredentialIsUnauthenticated() {
        assertCode(usage(Metadata()), Status.Code.UNAUTHENTICATED)
    }
}
