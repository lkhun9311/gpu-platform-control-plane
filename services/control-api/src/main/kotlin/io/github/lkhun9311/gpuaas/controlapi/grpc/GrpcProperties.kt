package io.github.lkhun9311.gpuaas.controlapi.grpc

import java.time.Duration
import org.springframework.boot.context.properties.ConfigurationProperties

/** kube-apiserver's default --request-timeout; a cluster that raises it needs a longer release-settle-after. */
private val APISERVER_REQUEST_TIMEOUT: Duration = Duration.ofSeconds(60)

/**
 * The gRPC port's settings.
 *
 * @param enabled false starts no gRPC server, for a deployment that wants REST only
 * @param port 0 picks a free port, which the tests use so that parallel contexts do not collide
 * @param maxCallDuration the longest a unary call, or one page of a stream, may take when the caller set no shorter
 *     deadline; a setting, not a measurement
 * @param maxStreamDuration the longest a whole StreamUsageRecords or StreamRollout call may take when the caller set no
 *     shorter deadline; a setting, not a measurement
 * @param rolloutPollInterval how often StreamRollout reads the InferenceDeployment; a setting, not a measurement
 * @param releasesEnabled true serves ModelReleaseService; it is off by default because its RPCs need RBAC on
 *     InferenceDeployments, GPUQuotaPolicies and namespaces that a deployment serving only keys and usage does not grant
 * @param releaseSettleAfter how old a release's intent must be, with no outcome beside it, before the reconciler reads
 *     what became of it off the object
 * @param releaseReconcileInterval how often the reconciler looks; a setting, not a measurement
 * @param tls the certificate the port serves with; the port does not start without one unless [plaintext] is on
 * @param plaintext true serves plaintext on the loopback address only, for local development
 * @param basicAuth true also accepts the REST accounts' passwords, for local development; refused
 *     without [plaintext], so only this machine can use them
 */
@ConfigurationProperties(prefix = "control-api.grpc")
data class GrpcProperties(
    val enabled: Boolean = true,
    val port: Int = 9090,
    val maxCallDuration: Duration = Duration.ofSeconds(10),
    val maxStreamDuration: Duration = Duration.ofMinutes(5),
    val rolloutPollInterval: Duration = Duration.ofSeconds(2),
    val releasesEnabled: Boolean = false,
    val releaseSettleAfter: Duration = Duration.ofMinutes(2),
    val releaseReconcileInterval: Duration = Duration.ofSeconds(30),
    val tls: Tls = Tls(),
    val plaintext: Boolean = false,
    val basicAuth: Boolean = false,
) {
    init {
        // On a port other Pods reach, a setting left on would be a second way in, by passwords nobody rotates.
        require(!basicAuth || plaintext) {
            "control-api.grpc.basic-auth is for local development and needs control-api.grpc.plaintext=true, which serves " +
                "the loopback address only"
        }
    }

    /**
     * @param certificateFile the PEM chain, leaf first
     * @param privateKeyFile the PEM PKCS#8 key of the leaf
     * @param reloadInterval how often both are read again, so a rotated certificate is served without a restart; a
     *     setting, not a measurement
     */
    data class Tls(
        val certificateFile: String = "",
        val privateKeyFile: String = "",
        val reloadInterval: Duration = Duration.ofMinutes(1),
    ) {
        init {
            // The reload waits whole milliseconds, and its scheduler refuses a wait of none with no word of the setting.
            require(reloadInterval.toMillis() >= 1) {
                "control-api.grpc.tls.reload-interval ($reloadInterval) must be at least 1ms"
            }
        }
    }

    init {
        // A stream shorter than one page's cap would let a single slow page outlast the stream's own bound.
        require(maxStreamDuration >= maxCallDuration) {
            "control-api.grpc.max-stream-duration ($maxStreamDuration) is shorter than max-call-duration ($maxCallDuration)"
        }
        // An intent settled while its update can still land would be recorded as not applied and then be applied.
        // It holds only where releases are served, because nothing is reconciled elsewhere.
        // The update is sent within the call, and the apiserver works on it for at most its own request timeout after.
        require(!releasesEnabled || releaseSettleAfter >= maxCallDuration + APISERVER_REQUEST_TIMEOUT) {
            "control-api.grpc.release-settle-after ($releaseSettleAfter) is shorter than max-call-duration " +
                "($maxCallDuration) and the apiserver's request timeout ($APISERVER_REQUEST_TIMEOUT) together"
        }
        // Zero would read the apiserver in a busy loop for as long as a rollout stream lasts.
        // The stream waits whole milliseconds, so anything under one would truncate to no wait at all.
        require(rolloutPollInterval.toMillis() >= 1) {
            "control-api.grpc.rollout-poll-interval ($rolloutPollInterval) must be at least 1ms"
        }
    }
}
