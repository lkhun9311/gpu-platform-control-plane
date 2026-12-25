package io.github.lkhun9311.gpuaas.controlapi.grpc

import io.github.lkhun9311.gpuaas.controlapi.security.TestIssuer
import io.grpc.ManagedChannel
import io.grpc.Metadata
import io.grpc.Server
import io.grpc.Status
import io.grpc.StatusException
import io.grpc.inprocess.InProcessChannelBuilder
import io.grpc.inprocess.InProcessServerBuilder
import java.util.Base64
import org.assertj.core.api.Assertions.assertThat
import org.assertj.core.api.Assertions.fail

/**
 * An in-process server built by the production [GrpcServices.bindTo], so the interceptor chain under test is the one
 * the real port runs.
 */
class InProcessGrpc(services: GrpcServices) : AutoCloseable {
    private val name = InProcessServerBuilder.generateName()
    private val server: Server = services.bindTo(InProcessServerBuilder.forName(name)).build().start()
    val channel: ManagedChannel = InProcessChannelBuilder.forName(name).build()

    override fun close() {
        channel.shutdownNow()
        server.shutdownNow()
    }
}

/** The caller bound to [user]'s ServiceAccount in [TestIssuer], as every deployment's callers prove themselves. */
fun signedIn(user: String): Metadata = TestIssuer.bearer(TestIssuer.token(user))

/** [user]'s claims under the issuer's key ID, signed with a key that is not the issuer's. */
fun forged(user: String): Metadata =
    TestIssuer.bearer(TestIssuer.sign(TestIssuer.claims(user).build(), TestIssuer.key(TestIssuer.KEY.keyID)))

fun basic(user: String, password: String = "$user-pw"): Metadata = Metadata().apply {
    put(AUTHORIZATION, "Basic " + Base64.getEncoder().encodeToString("$user:$password".toByteArray()))
}

/** Runs the call and returns the status it failed with, failing the test if it succeeded. */
inline fun statusOf(call: () -> Any?): Status {
    try {
        call()
    } catch (e: StatusException) {
        return e.status
    }
    fail<Unit>("the call succeeded")
    error("unreachable")
}

fun assertCode(status: Status, code: Status.Code) {
    assertThat(status.code).describedAs(status.toString()).isEqualTo(code)
}
