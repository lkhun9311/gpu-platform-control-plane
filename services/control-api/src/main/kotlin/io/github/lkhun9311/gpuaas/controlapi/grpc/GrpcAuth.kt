package io.github.lkhun9311.gpuaas.controlapi.grpc

import io.github.lkhun9311.gpuaas.controlapi.security.TokenCallers
import io.grpc.Context
import io.grpc.Contexts
import io.grpc.Metadata
import io.grpc.ServerCall
import io.grpc.ServerCallHandler
import io.grpc.ServerInterceptor
import io.grpc.Status
import java.util.Base64
import org.slf4j.LoggerFactory
import org.springframework.security.access.AccessDeniedException
import org.springframework.security.authentication.AuthenticationProvider
import org.springframework.security.authentication.AuthenticationServiceException
import org.springframework.security.authentication.UsernamePasswordAuthenticationToken
import org.springframework.security.core.Authentication
import org.springframework.security.core.AuthenticationException

/** The authenticated caller of the current call, set by [CallAuthInterceptor]. */
val CALLER: Context.Key<Authentication> = Context.key("control-api-caller")

val AUTHORIZATION: Metadata.Key<String> = Metadata.Key.of("authorization", Metadata.ASCII_STRING_MARSHALLER)

/**
 * Authenticates every call before any handler runs, by the signed token it carries.
 * Whichever way a caller proves itself, it becomes the one [io.github.lkhun9311.gpuaas.controlapi.security.Caller] every
 * permission is decided on.
 *
 * @param basic checks the REST accounts' passwords, for local development; null refuses Basic credentials
 */
class CallAuthInterceptor(
    private val tokens: TokenCallers,
    private val basic: AuthenticationProvider?,
) : ServerInterceptor {

    private val log = LoggerFactory.getLogger(CallAuthInterceptor::class.java)

    override fun <Q, R> interceptCall(
        call: ServerCall<Q, R>,
        headers: Metadata,
        next: ServerCallHandler<Q, R>,
    ): ServerCall.Listener<Q> {
        val auth = try {
            authenticate(headers.get(AUTHORIZATION))
        } catch (e: AuthenticationServiceException) {
            // Nothing was learned about the caller, so it is told to try again and not that its token is bad.
            // One line without a trace, because every call writes it for as long as the issuer is away.
            log.warn("a call to {} could not be authenticated: {}", call.methodDescriptor.fullMethodName, reason(e))
            return refuse(call, Status.UNAVAILABLE.withDescription("the caller's identity cannot be checked now"))
        } catch (e: AuthenticationException) {
            // The caller is told neither which check failed nor whether an account exists; the log says it.
            log.info("a call to {} was refused: {}", call.methodDescriptor.fullMethodName, reason(e))
            return refuse(call, Status.UNAUTHENTICATED.withDescription(REQUIRED))
        } catch (e: AccessDeniedException) {
            return refuse(call, Status.PERMISSION_DENIED.withDescription(e.message))
        } ?: return refuse(call, Status.UNAUTHENTICATED.withDescription(REQUIRED))
        return Contexts.interceptCall(Context.current().withValue(CALLER, auth), call, headers, next)
    }

    /**
     * Why a call was refused, on one line of bounded length.
     * The JWT library quotes the token's header, which is read before the signature is checked, so this text can be
     * anything the sender chose.
     */
    private fun reason(e: Throwable) = generateSequence(e) { it.cause }.mapNotNull { it.message }.distinct()
        .joinToString(": ").replace(NOT_PRINTABLE, "?").take(REASON_LIMIT)

    private fun <Q, R> refuse(call: ServerCall<Q, R>, status: Status): ServerCall.Listener<Q> {
        call.close(status, Metadata())
        return object : ServerCall.Listener<Q>() {}
    }

    /** Null when the call carries no credential this port reads. */
    private fun authenticate(header: String?): Authentication? {
        header?.credentialOf("Bearer")?.let {
            val caller = tokens.authenticate(it)
            return UsernamePasswordAuthenticationToken.authenticated(caller, null, caller.authorities)
        }
        val provider = basic ?: return null
        val decoded = try {
            String(Base64.getDecoder().decode(header?.credentialOf("Basic") ?: return null), Charsets.UTF_8)
        } catch (e: IllegalArgumentException) {
            return null
        }
        val colon = decoded.indexOf(':')
        if (colon < 0) {
            return null
        }
        return provider.authenticate(
            UsernamePasswordAuthenticationToken.unauthenticated(decoded.substring(0, colon), decoded.substring(colon + 1)),
        )?.takeIf { it.isAuthenticated }
    }

    private fun String.credentialOf(scheme: String): String? =
        if (regionMatches(0, "$scheme ", 0, scheme.length + 1, ignoreCase = true)) substring(scheme.length + 1).trim() else null

    private companion object {
        /** Names what is accepted, so a client still sending a password learns why it stopped working. */
        const val REQUIRED = "a valid bearer token is required"

        /** Everything but plain ASCII, because a log viewer may break a line at more than a line feed. */
        val NOT_PRINTABLE = Regex("[^\\x20-\\x7e]")

        const val REASON_LIMIT = 300
    }
}
