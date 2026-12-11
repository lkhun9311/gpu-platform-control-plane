package io.github.lkhun9311.gpuaas.controlapi.grpc

import io.grpc.Context
import io.grpc.Contexts
import io.grpc.Metadata
import io.grpc.ServerCall
import io.grpc.ServerCallHandler
import io.grpc.ServerInterceptor
import io.grpc.Status
import java.util.Base64
import org.springframework.security.authentication.AuthenticationProvider
import org.springframework.security.authentication.UsernamePasswordAuthenticationToken
import org.springframework.security.core.Authentication
import org.springframework.security.core.AuthenticationException

/** The authenticated caller of the current call, set by [BasicAuthInterceptor]. */
val CALLER: Context.Key<Authentication> = Context.key("control-api-caller")

val AUTHORIZATION: Metadata.Key<String> = Metadata.Key.of("authorization", Metadata.ASCII_STRING_MARSHALLER)

/**
 * Authenticates every call with the REST accounts before any handler runs.
 * The password check is the provider's, built over the same UserDetailsService and PasswordEncoder as the REST filter
 * chain, so the two ports cannot disagree about who a caller is.
 */
class BasicAuthInterceptor(private val provider: AuthenticationProvider) : ServerInterceptor {

    override fun <Q, R> interceptCall(
        call: ServerCall<Q, R>,
        headers: Metadata,
        next: ServerCallHandler<Q, R>,
    ): ServerCall.Listener<Q> {
        val auth = authenticate(headers.get(AUTHORIZATION))
        if (auth == null) {
            // The description names no account and no reason, so a refusal does not tell an unknown user from a bad
            // password.
            call.close(Status.UNAUTHENTICATED.withDescription("credentials required"), Metadata())
            return object : ServerCall.Listener<Q>() {}
        }
        return Contexts.interceptCall(Context.current().withValue(CALLER, auth), call, headers, next)
    }

    private fun authenticate(header: String?): Authentication? {
        if (header == null || !header.regionMatches(0, "Basic ", 0, 6, ignoreCase = true)) {
            return null
        }
        val decoded = try {
            String(Base64.getDecoder().decode(header.substring(6).trim()), Charsets.UTF_8)
        } catch (e: IllegalArgumentException) {
            return null
        }
        val colon = decoded.indexOf(':')
        if (colon < 0) {
            return null
        }
        val token = UsernamePasswordAuthenticationToken.unauthenticated(
            decoded.substring(0, colon),
            decoded.substring(colon + 1),
        )
        return try {
            provider.authenticate(token)?.takeIf { it.isAuthenticated }
        } catch (e: AuthenticationException) {
            null
        }
    }
}
