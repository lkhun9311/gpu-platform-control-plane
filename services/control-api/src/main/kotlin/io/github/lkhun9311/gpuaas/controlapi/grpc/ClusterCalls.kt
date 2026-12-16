package io.github.lkhun9311.gpuaas.controlapi.grpc

import io.grpc.Context
import io.grpc.Status
import io.grpc.StatusException
import java.time.Duration
import java.util.concurrent.TimeUnit
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.TimeoutCancellationException
import kotlinx.coroutines.runInterruptible
import kotlinx.coroutines.withTimeout
import org.slf4j.LoggerFactory

/**
 * Runs a handler's blocking Kubernetes call inside the call's deadline.
 *
 * It is DomainCalls without the transaction: the release use cases read and write the apiserver, not Postgres, so
 * there is no statement to bound and no connection to free.
 * The worker is interrupted at the deadline, which aborts the client's HTTP wait; a write the apiserver already
 * accepted stays written, and the caller learns of it from the object, not from this call.
 */
class ClusterCalls(private val cap: Duration) {

    private val log = LoggerFactory.getLogger(ClusterCalls::class.java)

    /**
     * @param ceilingMillis a further bound on this call, such as what is left of a stream's own cap; null for none
     */
    suspend fun <T> run(ceilingMillis: Long? = null, block: () -> T): T {
        val budget = minOf(budgetMillis(), ceilingMillis ?: Long.MAX_VALUE)
        if (budget <= 0) {
            throw StatusException(Status.DEADLINE_EXCEEDED.withDescription("the deadline had passed before the call ran"))
        }
        try {
            return withTimeout(budget) { runInterruptible(Dispatchers.IO) { block() } }
        } catch (e: TimeoutCancellationException) {
            throw StatusException(toStatus(e))
        } catch (e: CancellationException) {
            throw e
        } catch (e: Exception) {
            val status = toStatus(e)
            if (status.code == Status.Code.INTERNAL) {
                log.error("gRPC call failed", e)
            }
            throw StatusException(status, null)
        }
    }

    private fun budgetMillis(): Long {
        val deadline = Context.current().deadline ?: return cap.toMillis()
        return minOf(cap.toMillis(), deadline.timeRemaining(TimeUnit.MILLISECONDS))
    }
}
