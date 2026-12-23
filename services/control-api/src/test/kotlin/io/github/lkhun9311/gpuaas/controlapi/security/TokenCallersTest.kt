package io.github.lkhun9311.gpuaas.controlapi.security

import com.nimbusds.jose.jwk.JWKSet
import com.nimbusds.jose.jwk.RSAKey
import com.nimbusds.jose.util.Resource
import com.nimbusds.jose.util.ResourceRetriever
import io.github.lkhun9311.gpuaas.controlapi.config.Role
import io.github.lkhun9311.gpuaas.controlapi.config.TokenProperties
import java.io.IOException
import java.net.URL
import java.nio.file.Files
import java.nio.file.Path
import org.assertj.core.api.Assertions.assertThat
import org.assertj.core.api.Assertions.assertThatThrownBy
import org.junit.jupiter.api.Test
import org.junit.jupiter.api.io.TempDir
import org.springframework.security.authentication.AuthenticationServiceException
import org.springframework.security.authentication.BadCredentialsException

/**
 * Where the issuer's keys come from, and the configurations that are refused at startup.
 *
 * Mutations that turn this red: read the key set file once, accept a jwk-set-uri that is not https, or skip
 * Caller.bound for a token caller.
 */
class TokenCallersTest {

    @TempDir
    lateinit var dir: Path

    private fun issuer(
        uri: String? = null,
        file: String? = null,
        name: String = TestIssuer.ISSUER,
        callers: List<TokenProperties.TokenCaller> = listOf(caller("alice")),
    ) = TokenProperties.Issuer(name, TestIssuer.AUDIENCE, uri, file, callers)

    private fun caller(user: String, role: Role = Role.TENANT_ADMIN, tenant: String? = "team-a") =
        TokenProperties.TokenCaller(TestIssuer.subject(user), role, tenant, null)

    private fun of(vararg issuers: TokenProperties.Issuer) = TokenCallers(TokenProperties(issuers.toList()))

    /** An issuer on the network that serves [keys], or fails while there are none. */
    private class Remote(var keys: List<RSAKey>) : ResourceRetriever {
        var fetches = 0

        override fun retrieveResource(url: URL): Resource {
            fetches++
            if (keys.isEmpty()) throw IOException("the issuer does not answer")
            return Resource(JWKSet(keys).toString(), "application/json")
        }
    }

    private fun remote(keys: Remote) = TokenCallers(TokenProperties(listOf(issuer(uri = "https://issuer.test/keys"))), keys)

    private fun token(key: RSAKey) = TestIssuer.sign(TestIssuer.claims("alice").build(), key)

    @Test
    fun aRotatedKeySetFileIsReadWithoutARestart() {
        val file = dir.resolve("jwks.json")
        val old = TestIssuer.key("old")
        val new = TestIssuer.key("new")
        TestIssuer.publish(file, old)
        val callers = of(issuer(file = file.toString()))
        assertThat(callers.authenticate(token(old)).tenant()).isEqualTo("team-a")
        assertThatThrownBy { callers.authenticate(token(new)) }.isInstanceOf(BadCredentialsException::class.java)

        TestIssuer.publish(file, new)
        assertThat(callers.authenticate(token(new)).tenant()).isEqualTo("team-a")
        // The key the issuer withdrew vouches for nobody any more.
        assertThatThrownBy { callers.authenticate(token(old)) }.isInstanceOf(BadCredentialsException::class.java)
    }

    /** Keys that cannot be read say nothing about the token, and never let it through. */
    @Test
    fun anUnreadableKeySetIsNotTheTokensFault() {
        val file = dir.resolve("jwks.json")
        TestIssuer.publish(file, TestIssuer.KEY)
        val callers = of(issuer(file = file.toString()))
        Files.writeString(file, "{")
        assertThatThrownBy { callers.authenticate(TestIssuer.token("alice")) }
            .isInstanceOf(AuthenticationServiceException::class.java)
    }

    @Test
    fun fetchedKeysAreCachedAndFetchedAgainForAKeyTheyLack() {
        val old = TestIssuer.key("old")
        val new = TestIssuer.key("new")
        val issuer = Remote(listOf(old))
        val callers = remote(issuer)
        repeat(3) { assertThat(callers.authenticate(token(old)).tenant()).isEqualTo("team-a") }
        assertThat(issuer.fetches).isEqualTo(1)
        issuer.keys = listOf(old, new)
        assertThat(callers.authenticate(token(new)).tenant()).isEqualTo("team-a")
        assertThat(issuer.fetches).isEqualTo(2)
    }

    /** Tokens naming keys that do not exist are refused as bad, however often they come, and do not flood the issuer. */
    @Test
    fun unknownKeyIdsAreRefusedAndDoNotFloodTheIssuer() {
        val issuer = Remote(listOf(TestIssuer.KEY))
        val callers = remote(issuer)
        val stranger = TestIssuer.key("stranger")
        repeat(20) {
            assertThatThrownBy { callers.authenticate(token(stranger)) }.isInstanceOf(BadCredentialsException::class.java)
        }
        assertThat(issuer.fetches).isLessThanOrEqualTo(3)
        assertThat(callers.authenticate(token(TestIssuer.KEY)).tenant()).isEqualTo("team-a")
    }

    @Test
    fun anIssuerThatDoesNotAnswerIsNotTheTokensFault() {
        assertThatThrownBy { remote(Remote(emptyList())).authenticate(TestIssuer.token("alice")) }
            .isInstanceOf(AuthenticationServiceException::class.java)
    }

    @Test
    fun aConfigurationThatCouldNotBeMeantIsRefusedAtStartup() {
        val file = dir.resolve("jwks.json").also { TestIssuer.publish(it, TestIssuer.KEY) }.toString()
        fun assertRefused(message: String, vararg issuers: TokenProperties.Issuer) {
            assertThatThrownBy { of(*issuers) }.describedAs(message)
                .isInstanceOf(IllegalStateException::class.java).hasMessageContaining(message)
        }
        assertRefused("must be https", issuer(uri = "http://issuer.test/keys"))
        assertRefused("and not both", issuer())
        assertRefused("and not both", issuer(uri = "https://issuer.test/keys", file = file))
        assertRefused("cannot be read", issuer(file = dir.resolve("absent.json").toString()))
        assertRefused("listed twice", issuer(file = file), issuer(file = file))
        assertRefused("listed twice", issuer(file = file, callers = listOf(caller("alice"), caller("alice", Role.VIEWER))))
        // The rule of the password accounts, from the same place.
        assertRefused("names no tenant", issuer(file = file, callers = listOf(caller("alice", tenant = " "))))
        assertRefused("names a tenant", issuer(file = file, callers = listOf(caller("alice", Role.USAGE_READER))))
        assertThat(of(issuer(file = file)).configured()).isTrue()
        assertThat(of().configured()).isFalse()
    }
}
