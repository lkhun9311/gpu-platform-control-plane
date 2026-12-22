package io.github.lkhun9311.gpuaas.controlapi.grpc

import io.fabric8.kubernetes.client.KubernetesClientException
import io.grpc.Status
import io.grpc.StatusException
import io.github.lkhun9311.gpuaas.controlapi.release.ClusterUnavailableException
import java.io.InterruptedIOException
import java.net.SocketTimeoutException
import java.time.Duration
import kotlinx.coroutines.runBlocking
import org.assertj.core.api.Assertions.assertThat
import org.assertj.core.api.Assertions.assertThatThrownBy
import org.junit.jupiter.api.Test

/** The deadline bound on blocking Kubernetes calls, and the poll interval setting that paces the rollout stream. */
class ClusterCallsTest {

    /**
     * Fabric8 turns the interrupt that ends a call at its deadline into a KubernetesClientException around an
     * InterruptedIOException, so the call reaches the generic catch and not the timeout one.
     * It is still the deadline's doing, and the caller must hear DEADLINE_EXCEEDED, not INTERNAL.
     */
    @Test
    fun aWrappedInterruptAtTheDeadlineIsDeadlineExceeded() {
        val calls = ClusterCalls(Duration.ofMillis(200))
        val status = try {
            runBlocking {
                calls.run<Unit> {
                    try {
                        Thread.sleep(10_000)
                    } catch (e: InterruptedException) {
                        throw KubernetesClientException("request interrupted", InterruptedIOException("interrupted"))
                    }
                }
            }
            null
        } catch (e: StatusException) {
            e.status
        }
        assertThat(status?.code).describedAs(status.toString()).isEqualTo(Status.Code.DEADLINE_EXCEEDED)
    }

    /** A positive interval below a millisecond would truncate to delay(0) and poll the apiserver in a busy loop. */
    @Test
    fun aPollIntervalBelowAMillisecondIsRefused() {
        assertThatThrownBy { GrpcProperties(rolloutPollInterval = Duration.ofNanos(500_000)) }
            .isInstanceOf(IllegalArgumentException::class.java)
        assertThat(GrpcProperties(rolloutPollInterval = Duration.ofMillis(1)).rolloutPollInterval).isEqualTo(Duration.ofMillis(1))
    }

    /**
     * A socket timeout is an InterruptedIOException too, but it is the apiserver not answering in time, well inside the
     * caller's budget, so the caller must hear UNAVAILABLE and may retry, not that the server's call limit was reached.
     */
    @Test
    fun aKubernetesSocketTimeoutIsUnavailable() {
        val calls = ClusterCalls(Duration.ofSeconds(30))
        val status = try {
            runBlocking {
                calls.run<Unit> {
                    throw ClusterUnavailableException(
                        "the Kubernetes API is unavailable",
                        KubernetesClientException("timeout", SocketTimeoutException("Read timed out")),
                    )
                }
            }
            null
        } catch (e: StatusException) {
            e.status
        }
        assertThat(status?.code).describedAs(status.toString()).isEqualTo(Status.Code.UNAVAILABLE)
    }
}
