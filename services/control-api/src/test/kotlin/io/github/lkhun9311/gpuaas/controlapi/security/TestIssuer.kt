package io.github.lkhun9311.gpuaas.controlapi.security

import com.nimbusds.jose.JOSEObjectType
import com.nimbusds.jose.JWSAlgorithm
import com.nimbusds.jose.JWSHeader
import com.nimbusds.jose.crypto.RSASSASigner
import com.nimbusds.jose.jwk.JWKSet
import com.nimbusds.jose.jwk.RSAKey
import com.nimbusds.jose.jwk.gen.RSAKeyGenerator
import com.nimbusds.jwt.JWTClaimsSet
import com.nimbusds.jwt.SignedJWT
import io.github.lkhun9311.gpuaas.controlapi.grpc.AUTHORIZATION
import io.grpc.Metadata
import java.nio.file.Files
import java.nio.file.Path
import java.time.Duration
import java.time.Instant
import java.util.Date
import org.springframework.test.context.DynamicPropertyRegistry

/**
 * Stands in for the issuers of the callers' tokens: keys made for this test run, whose public halves the control API reads
 * as key set files, as it reads a kind cluster's.
 * The first is a cluster's apiserver and names the callers most tests use.
 */
object TestIssuer {

    const val ISSUER = "https://issuer.test"
    const val AUDIENCE = "control-api"

    /** The subject each test account is bound under, with the accounts' roles and tenants of application-test.yaml. */
    val SUBJECTS = mapOf(
        "root" to ("ADMIN" to null),
        "alice" to ("TENANT_ADMIN" to "team-a"),
        "victor" to ("VIEWER" to "team-a"),
        "bob" to ("TENANT_ADMIN" to "team-b"),
        "billing" to ("USAGE_READER" to null),
    )

    /** A CI platform, in the shape GitHub Actions gives its tokens, with a key of its own. */
    const val PIPELINES = "https://pipelines.test"
    const val PIPELINE = "repo:example/models:environment:release"
    val PIPELINE_CLAIMS = mapOf("ref" to "refs/heads/main", "repository_id" to "1001")
    val PIPELINE_KEY: RSAKey = key("p1")

    /** A sign-in for people, in the shape Google gives its ID tokens, with a key and an audience of its own. */
    const val PEOPLE = "https://people.test"
    const val PEOPLE_AUDIENCE = "console-client"
    const val PERSON = "100000000000000000001"
    const val PERSON_ADMIN = "100000000000000000007"
    val PEOPLE_KEY: RSAKey = key("h1")

    val KEY: RSAKey = key("k1")

    val jwks: Path = published(KEY)

    private fun published(key: RSAKey): Path = Files.createTempFile("issuer", ".json").also {
        it.toFile().deleteOnExit()
        publish(it, key)
    }

    fun key(id: String): RSAKey = RSAKeyGenerator(2048).keyID(id).generate()

    fun publish(to: Path, vararg keys: RSAKey) {
        // JWKSet.toString leaves private parameters out, as an issuer does.
        Files.writeString(to, JWKSet(keys.toList()).toString())
    }

    fun subject(user: String) = "system:serviceaccount:callers:$user"

    /** The name the audit log gives [user]. */
    fun name(user: String) = "$ISSUER#${subject(user)}"

    /**
     * The claims of a token the control API accepts, for a test to spoil one of.
     * It was issued a while ago, because a token that expires before it was issued is refused for that and not for
     * its age.
     */
    fun claims(user: String, now: Instant = Instant.now()): JWTClaimsSet.Builder = JWTClaimsSet.Builder()
        .issuer(ISSUER).audience(AUDIENCE).subject(subject(user))
        .issueTime(Date.from(now.minus(Duration.ofMinutes(10)))).expirationTime(Date.from(now.plus(Duration.ofMinutes(10))))

    /** The bound pipeline's token, with [change] applied to its claims. */
    fun pipeline(change: JWTClaimsSet.Builder.() -> Unit = {}): String = sign(
        claims("").issuer(PIPELINES).subject(PIPELINE)
            .apply { PIPELINE_CLAIMS.forEach { (name, value) -> claim(name, value) } }.apply(change).build(),
        PIPELINE_KEY,
    )

    /** The bound person's token, with [change] applied to its claims. */
    fun person(change: JWTClaimsSet.Builder.() -> Unit = {}): String = sign(
        claims("").issuer(PEOPLE).audience(PEOPLE_AUDIENCE).subject(PERSON).claim("email", "pat@people.test")
            .claim("name", "Pat Example").apply(change).build(),
        PEOPLE_KEY,
    )

    fun sign(claims: JWTClaimsSet, key: RSAKey = KEY): String =
        SignedJWT(JWSHeader.Builder(JWSAlgorithm.RS256).keyID(key.keyID).type(JOSEObjectType.JWT).build(), claims)
            .apply { sign(RSASSASigner(key)) }.serialize()

    fun token(user: String): String = sign(claims(user).build())

    fun bearer(token: String): Metadata = Metadata().apply { put(AUTHORIZATION, "Bearer $token") }

    @JvmStatic
    fun register(registry: DynamicPropertyRegistry) {
        fun issuer(n: Int, name: String, kind: String, audience: String, keys: Path): String {
            val issuer = "control-api.tokens.issuers[$n]"
            registry.add("$issuer.issuer") { name }
            registry.add("$issuer.kind") { kind }
            registry.add("$issuer.audience") { audience }
            registry.add("$issuer.jwk-set-file") { keys.toString() }
            return issuer
        }
        fun caller(at: String, subject: String, role: String, tenant: String?) {
            registry.add("$at.subject") { subject }
            registry.add("$at.role") { role }
            tenant?.let { registry.add("$at.tenant") { it } }
        }
        val workloads = issuer(0, ISSUER, "WORKLOAD", AUDIENCE, jwks)
        SUBJECTS.entries.forEachIndexed { n, (user, access) ->
            caller("$workloads.callers[$n]", subject(user), access.first, access.second)
        }
        val pipeline = issuer(1, PIPELINES, "PIPELINE", AUDIENCE, published(PIPELINE_KEY)) + ".callers[0]"
        caller(pipeline, PIPELINE, "TENANT_ADMIN", "team-a")
        PIPELINE_CLAIMS.entries.forEachIndexed { n, (name, value) ->
            registry.add("$pipeline.claims[$n].name") { name }
            registry.add("$pipeline.claims[$n].value") { value }
        }
        val people = issuer(2, PEOPLE, "PERSON", PEOPLE_AUDIENCE, published(PEOPLE_KEY))
        caller("$people.callers[0]", PERSON, "VIEWER", "team-a")
        caller("$people.callers[1]", PERSON_ADMIN, "ADMIN", null)
    }
}
