package io.github.lkhun9311.gpuaas.controlapi.grpc

import io.github.lkhun9311.gpuaas.controlapi.release.CallDeadline
import io.grpc.Context
import io.grpc.Status
import io.grpc.StatusException
import java.io.InterruptedIOException
import java.net.SocketTimeoutException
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
        val started = System.nanoTime()
        // The deadline goes to the worker thread as well, because the interrupt below stops only the wait for a write
        // and the write itself has to know when it must give up.
        val deadline = started + TimeUnit.MILLISECONDS.toNanos(budget)
        try {
            return withTimeout(budget) { runInterruptible(Dispatchers.IO) { CallDeadline.within(deadline) { block() } } }
        } catch (e: TimeoutCancellationException) {
            throw StatusException(toStatus(e))
        } catch (e: CancellationException) {
            throw e
        } catch (e: Exception) {
            // The interrupt that ends a call at its deadline reaches here wrapped, because Fabric8 turns it into an
            // InterruptedIOException inside its own exception, so the deadline is recognised by cause or by the time
            // spent, as DomainCalls does.
            val elapsed = TimeUnit.NANOSECONDS.toMillis(System.nanoTime() - started)
            val status = if (interrupted(e) || elapsed >= budget) {
                Status.DEADLINE_EXCEEDED.withDescription("the server's call limit was reached")
            } else {
                toStatus(e)
            }
            if (status.code == Status.Code.INTERNAL) {
                log.error("gRPC call failed", e)
            }
            throw StatusException(status, null)
        }
    }

    // A socket timeout is an InterruptedIOException as well, but it is the apiserver not answering in time, an outage
    // the caller may retry, so only an interrupt counts here; a timeout that used up the budget is still caught by time.
    private fun interrupted(e: Throwable): Boolean = generateSequence(e) { it.cause.takeIf { c -> c !== it } }
        .any { it is InterruptedException || it is InterruptedIOException && it !is SocketTimeoutException }

    /** What is left of a call that began at [startedNanos] on the nanoTime clock, for work after its [run]; never below 0. */
    fun leftSince(startedNanos: Long): Long {
        val spent = TimeUnit.NANOSECONDS.toMillis(System.nanoTime() - startedNanos)
        val caller = Context.current().deadline?.timeRemaining(TimeUnit.MILLISECONDS) ?: Long.MAX_VALUE
        return minOf(cap.toMillis() - spent, caller).coerceAtLeast(0)
    }

    private fun budgetMillis(): Long {
        val deadline = Context.current().deadline ?: return cap.toMillis()
        return minOf(cap.toMillis(), deadline.timeRemaining(TimeUnit.MILLISECONDS))
    }
}
