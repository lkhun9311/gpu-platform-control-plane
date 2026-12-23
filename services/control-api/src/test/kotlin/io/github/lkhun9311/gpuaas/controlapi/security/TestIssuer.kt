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
 * Stands in for the issuer of the callers' tokens: a key made for this test run, whose public half the control API reads
 * as a key set file, as it reads a kind cluster's.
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

    /** Bound only when its token also says which repository it came from. */
    const val PIPELINE = "pipeline"
    const val REPOSITORY = "example/models"

    val KEY: RSAKey = key("k1")

    val jwks: Path = Files.createTempFile("issuer", ".json").also {
        it.toFile().deleteOnExit()
        publish(it, KEY)
    }

    fun key(id: String): RSAKey = RSAKeyGenerator(2048).keyID(id).generate()

    fun publish(to: Path, vararg keys: RSAKey) {
        // JWKSet.toString leaves private parameters out, as an issuer does.
        Files.writeString(to, JWKSet(keys.toList()).toString())
    }

    fun subject(user: String) = "ci:$user"

    /**
     * The claims of a token the control API accepts, for a test to spoil one of.
     * It was issued a while ago, because a token that expires before it was issued is refused for that and not for
     * its age.
     */
    fun claims(user: String, now: Instant = Instant.now()): JWTClaimsSet.Builder = JWTClaimsSet.Builder()
        .issuer(ISSUER).audience(AUDIENCE).subject(subject(user))
        .issueTime(Date.from(now.minus(Duration.ofMinutes(10)))).expirationTime(Date.from(now.plus(Duration.ofMinutes(10))))

    fun sign(claims: JWTClaimsSet, key: RSAKey = KEY): String =
        SignedJWT(JWSHeader.Builder(JWSAlgorithm.RS256).keyID(key.keyID).type(JOSEObjectType.JWT).build(), claims)
            .apply { sign(RSASSASigner(key)) }.serialize()

    fun token(user: String): String = sign(claims(user).build())

    fun bearer(token: String): Metadata = Metadata().apply { put(AUTHORIZATION, "Bearer $token") }

    @JvmStatic
    fun register(registry: DynamicPropertyRegistry) {
        val issuer = "control-api.tokens.issuers[0]"
        registry.add("$issuer.issuer") { ISSUER }
        registry.add("$issuer.audience") { AUDIENCE }
        registry.add("$issuer.jwk-set-file") { jwks.toString() }
        SUBJECTS.entries.forEachIndexed { n, (user, access) ->
            registry.add("$issuer.callers[$n].subject") { subject(user) }
            registry.add("$issuer.callers[$n].role") { access.first }
            access.second?.let { t -> registry.add("$issuer.callers[$n].tenant") { t } }
        }
        val pipeline = "$issuer.callers[${SUBJECTS.size}]"
        registry.add("$pipeline.subject") { subject(PIPELINE) }
        registry.add("$pipeline.role") { "VIEWER" }
        registry.add("$pipeline.tenant") { "team-a" }
        registry.add("$pipeline.claims[0].name") { "job_repository" }
        registry.add("$pipeline.claims[0].value") { REPOSITORY }
    }
}
