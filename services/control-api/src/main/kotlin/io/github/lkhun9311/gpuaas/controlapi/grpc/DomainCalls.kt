package io.github.lkhun9311.gpuaas.controlapi.grpc

import io.grpc.Context
import io.grpc.Status
import io.grpc.StatusException
import java.lang.reflect.UndeclaredThrowableException
import java.time.Duration
import java.util.concurrent.TimeUnit
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.TimeoutCancellationException
import kotlinx.coroutines.runInterruptible
import kotlinx.coroutines.withTimeout
import org.slf4j.LoggerFactory
import org.springframework.jdbc.core.simple.JdbcClient
import org.springframework.transaction.support.TransactionTemplate

/**
 * Runs a handler's blocking domain call inside the call's deadline, the database work included.
 *
 * A coroutine timeout alone cannot stop a PostgreSQL socket read, so a stalled query would hold its pooled connection
 * after the caller was answered.
 * Each call therefore runs in one read-only transaction whose first statement sets a transaction-local
 * statement_timeout from the remaining deadline, and Postgres itself cancels a statement that outlives it.
 *
 * SET LOCAL through set_config was chosen over JDBC's Statement.setQueryTimeout for three reasons.
 * The JDBC timeout is whole seconds, which would round a sub-second deadline up to a second.
 * pgjdbc enforces it from a client-side timer that sends a cancel over a second connection, whereas statement_timeout
 * is enforced by the server running the statement.
 * And a transaction-local setting ends with the transaction, so it cannot leak into the next borrower of the
 * connection.
 *
 * The limit applies to each statement, so a call of several statements could spend up to that many times the
 * remaining budget in the database; every use case behind the gRPC port runs one or two short statements.
 *
 * @param readOnlyTx a transaction template the calls run in; the use cases join it, so they share its connection
 */
class DomainCalls(
    private val readOnlyTx: TransactionTemplate,
    private val jdbc: JdbcClient,
    private val cap: Duration,
) {

    private val log = LoggerFactory.getLogger(DomainCalls::class.java)

    /**
     * @param ceilingMillis a further bound on this call, such as what is left of a stream's own cap; null for none
     */
    suspend fun <T> run(ceilingMillis: Long? = null, block: () -> T): T {
        val budget = minOf(budgetMillis(), ceilingMillis ?: Long.MAX_VALUE)
        if (budget <= 0) {
            throw StatusException(Status.DEADLINE_EXCEEDED.withDescription("the deadline had passed before the call ran"))
        }
        val started = System.nanoTime()
        try {
            // The coroutine timeout sits a grace period above the statement timeout, so the database's own cancel is
            // what normally ends a stalled call and the worker is not interrupted in the middle of JDBC.
            return withTimeout(budget + GRACE.toMillis()) {
                runInterruptible(Dispatchers.IO) {
                    try {
                        readOnlyTx.execute {
                            jdbc.sql("SELECT set_config('statement_timeout', ?, true)")
                                .param("${budget}ms")
                                .query(String::class.java)
                                .single()
                            block()
                        } as T
                    } catch (e: UndeclaredThrowableException) {
                        // TransactionTemplate wraps a checked InterruptedException; unwrapped, runInterruptible reads it as
                        // the cancellation it is and the call ends as DEADLINE_EXCEEDED rather than INTERNAL.
                        throw (e.cause as? InterruptedException) ?: e
                    }
                }
            }
        } catch (e: TimeoutCancellationException) {
            throw StatusException(toStatus(e))
        } catch (e: CancellationException) {
            // The caller went away or its deadline passed; the call is already closed, so there is nothing to map.
            throw e
        } catch (e: Exception) {
            // A worker interrupted in the middle of JDBC fails with whatever the driver makes of it, not with a
            // cancellation, so a failure after the backstop fired is still the deadline's doing.
            val elapsed = TimeUnit.NANOSECONDS.toMillis(System.nanoTime() - started)
            val status = if (elapsed >= budget + GRACE.toMillis()) {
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

    /** The shorter of the server's cap and what is left of the caller's deadline, if it set one. */
    private fun budgetMillis(): Long {
        val deadline = Context.current().deadline ?: return cap.toMillis()
        return minOf(cap.toMillis(), deadline.timeRemaining(TimeUnit.MILLISECONDS))
    }

    companion object {
        /** How long past the statement timeout the coroutine waits for the database's cancel to arrive; a setting. */
        val GRACE: Duration = Duration.ofSeconds(1)
    }
}
