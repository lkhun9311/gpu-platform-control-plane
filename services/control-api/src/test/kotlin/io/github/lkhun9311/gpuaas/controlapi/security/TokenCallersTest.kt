package io.github.lkhun9311.gpuaas.controlapi.security

import com.nimbusds.jose.jwk.JWKSet
import com.nimbusds.jose.jwk.RSAKey
import com.nimbusds.jose.util.Resource
import com.nimbusds.jose.util.ResourceRetriever
import io.github.lkhun9311.gpuaas.controlapi.config.CallerKind
import io.github.lkhun9311.gpuaas.controlapi.config.ControlApiProperties
import io.github.lkhun9311.gpuaas.controlapi.config.Role
import io.github.lkhun9311.gpuaas.controlapi.config.TokenProperties
import java.io.IOException
import java.net.URL
import java.nio.file.Files
import java.nio.file.Path
import java.time.Duration
import java.util.concurrent.CountDownLatch
import java.util.concurrent.Executors
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicInteger
import org.assertj.core.api.Assertions.assertThat
import org.assertj.core.api.Assertions.assertThatThrownBy
import org.junit.jupiter.api.Test
import org.junit.jupiter.api.io.TempDir
import org.springframework.security.authentication.AuthenticationServiceException
import org.springframework.security.authentication.BadCredentialsException
import org.springframework.security.core.AuthenticationException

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
        kind: CallerKind = CallerKind.WORKLOAD,
    ) = TokenProperties.Issuer(name, kind, TestIssuer.AUDIENCE, uri, file, callers)

    private fun caller(user: String, role: Role = Role.TENANT_ADMIN, tenant: String? = "team-a") =
        TokenProperties.TokenCaller(TestIssuer.subject(user), role, tenant, null)

    private fun of(vararg issuers: TokenProperties.Issuer) = TokenCallers(TokenProperties(issuers.toList()))

    /** An issuer on the network that serves [keys], or fails while there are none. */
    private class Remote(@Volatile var keys: List<RSAKey>, private val answers: CountDownLatch? = null) : ResourceRetriever {
        private val count = AtomicInteger()
        val fetches get() = count.get()

        override fun retrieveResource(url: URL): Resource {
            count.incrementAndGet()
            answers?.await()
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

    /**
     * Tokens naming keys that do not exist are never served and do not flood the issuer.
     * Once the fetches are held back, a key the issuer has just begun to use looks the same as a made-up one, so the
     * answer is that it cannot be told now and not that the token is bad.
     */
    @Test
    fun unknownKeyIdsDoNotFloodTheIssuerAndAreNotJudgedUnseen() {
        val issuer = Remote(listOf(TestIssuer.KEY))
        val callers = remote(issuer)
        val stranger = TestIssuer.key("stranger")
        // The issuer was asked and does not have it.
        assertThatThrownBy { callers.authenticate(token(stranger)) }.isInstanceOf(BadCredentialsException::class.java)
        repeat(20) {
            assertThatThrownBy { callers.authenticate(token(stranger)) }.isInstanceOf(AuthenticationException::class.java)
        }
        assertThat(issuer.fetches).isLessThanOrEqualTo(3)
        val new = TestIssuer.key("new")
        issuer.keys = listOf(TestIssuer.KEY, new)
        assertThatThrownBy { callers.authenticate(token(new)) }.isInstanceOf(AuthenticationServiceException::class.java)
        assertThat(callers.authenticate(token(TestIssuer.KEY)).tenant()).isEqualTo("team-a")
    }

    @Test
    fun anIssuerThatDoesNotAnswerIsNotTheTokensFault() {
        assertThatThrownBy { remote(Remote(emptyList())).authenticate(TestIssuer.token("alice")) }
            .isInstanceOf(AuthenticationServiceException::class.java)
    }

    /** An outage is asked about a few times and not once per call, and the first answer afterwards ends it. */
    @Test
    fun anIssuerThatIsDownIsNotAskedForEveryCall() {
        val issuer = Remote(emptyList())
        val callers = remote(issuer)
        repeat(50) {
            assertThatThrownBy { callers.authenticate(TestIssuer.token("alice")) }
                .isInstanceOf(AuthenticationServiceException::class.java)
        }
        assertThat(issuer.fetches).isLessThanOrEqualTo(2)
    }

    /**
     * A connection that is accepted and then says nothing holds no caller past a bound shorter than a call's own 10 s,
     * and the callers that arrive meanwhile wait for the one fetch and start none beside it.
     */
    @Test
    fun anIssuerThatHangsHoldsNoCallerForLong() {
        val answers = CountDownLatch(1)
        val issuer = Remote(listOf(TestIssuer.KEY), answers)
        val callers = remote(issuer)
        val token = TestIssuer.token("alice")
        val pool = Executors.newFixedThreadPool(8)
        try {
            val started = System.nanoTime()
            val calls = (1..8).map { pool.submit<Throwable?> { runCatching { callers.authenticate(token) }.exceptionOrNull() } }
            val failures = calls.map { it.get(20, TimeUnit.SECONDS) }
            assertThat(Duration.ofNanos(System.nanoTime() - started)).isLessThan(Duration.ofSeconds(9))
            assertThat(failures).allSatisfy { assertThat(it).isInstanceOf(AuthenticationServiceException::class.java) }
            assertThat(issuer.fetches).isLessThanOrEqualTo(2)
        } finally {
            answers.countDown()
            pool.shutdownNow()
        }
    }

    /** What an issuer may vouch for is decided by its kind, so a binding of another kind under it is a mistake. */
    @Test
    fun anIssuerMayNameOneKindOfCallerOnly() {
        val file = dir.resolve("jwks.json").also { TestIssuer.publish(it, TestIssuer.KEY) }.toString()
        fun bind(kind: CallerKind, subject: String, vararg claims: Pair<String, String>) = of(
            issuer(
                file = file, kind = kind,
                callers = listOf(
                    TokenProperties.TokenCaller(
                        subject, Role.VIEWER, "team-a", claims.map { TokenProperties.RequiredClaim(it.first, it.second) },
                    ),
                ),
            ),
        )
        fun assertRefused(message: String, kind: CallerKind, subject: String, vararg claims: Pair<String, String>) {
            // The message goes to the log of a start that failed, so it names the entry and not who it is for.
            assertThatThrownBy { bind(kind, subject, *claims) }.describedAs("$kind $subject")
                .isInstanceOf(IllegalStateException::class.java).hasMessageContaining(message)
                .hasMessageContaining("callers[0]").hasMessageNotContaining(subject)
        }
        val account = "system:serviceaccount:billing:billing"
        val branch = "repo:example/models:ref:refs/heads/main"
        val environment = "repo:example/models:environment:release"
        bind(CallerKind.WORKLOAD, account)
        bind(CallerKind.PIPELINE, branch)
        bind(CallerKind.PIPELINE, environment, "ref" to "refs/heads/main")
        bind(CallerKind.PERSON, TestIssuer.PERSON)

        assertRefused("a ServiceAccount", CallerKind.WORKLOAD, branch)
        assertRefused("a ServiceAccount", CallerKind.WORKLOAD, TestIssuer.PERSON)
        assertRefused("a ServiceAccount", CallerKind.WORKLOAD, "system:serviceaccount:billing")
        assertRefused("a ServiceAccount", CallerKind.WORKLOAD, "system:node:worker-1")
        assertRefused("a repository", CallerKind.PIPELINE, account)
        assertRefused("a repository", CallerKind.PIPELINE, TestIssuer.PERSON)
        assertRefused("a repository", CallerKind.PIPELINE, "repo:example/models:pull_request")
        // Every branch can run in an environment, so the environment alone does not say which code asks.
        assertRefused("the ref claim", CallerKind.PIPELINE, environment)
        assertRefused("a person", CallerKind.PERSON, account)
        assertRefused("a person", CallerKind.PERSON, branch)
        // An address can pass to someone else, and a subject cannot.
        assertRefused("a person", CallerKind.PERSON, "pat@people.test")
        assertRefused("the email claim", CallerKind.PERSON, TestIssuer.PERSON, "email" to "pat@people.test")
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
        assertRefused("contains a #", issuer(file = file, name = "https://issuer.test#a"))
        // The rule of the password accounts, from the same place.
        assertRefused("names no tenant", issuer(file = file, callers = listOf(caller("alice", tenant = " "))))
        assertRefused("names a tenant", issuer(file = file, callers = listOf(caller("alice", Role.USAGE_READER))))
        assertThat(of(issuer(file = file)).configured()).isTrue()
        assertThat(of().configured()).isFalse()
    }

    /** Both would be one actor in the audit log and one caller to a remembered operation. */
    @Test
    fun aPasswordAccountCannotTakeATokenCallersName() {
        val file = dir.resolve("jwks.json").also { TestIssuer.publish(it, TestIssuer.KEY) }.toString()
        val tokens = of(issuer(file = file))
        fun users(name: String) = SecurityConfig().users(
            ControlApiProperties(
                listOf(ControlApiProperties.User(name, "{noop}pw", Role.ADMIN, null)),
                ControlApiProperties.KeySnapshot(false, "ns", "secret", Duration.ofMinutes(1)),
                ControlApiProperties.Usage(null, null, Duration.ofMinutes(1), 1),
            ),
            tokens,
        )
        assertThat(users("root").loadUserByUsername("root").username).isEqualTo("root")
        assertThatThrownBy { users("${TestIssuer.ISSUER}#${TestIssuer.subject("alice")}") }
            .isInstanceOf(IllegalStateException::class.java).hasMessageContaining("name of a token caller")
    }
}
