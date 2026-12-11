package io.github.lkhun9311.gpuaas.controlapi.grpc

import io.github.lkhun9311.gpuaas.controlapi.error.InvalidRequestException
import io.github.lkhun9311.gpuaas.controlapi.error.NotFoundException
import io.github.lkhun9311.gpuaas.controlapi.key.KeyRevokedException
import io.grpc.Status
import io.grpc.StatusException
import java.time.Duration
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.TimeoutCancellationException
import kotlinx.coroutines.runInterruptible
import kotlinx.coroutines.withTimeout
import org.slf4j.LoggerFactory
import org.springframework.dao.DataAccessResourceFailureException
import org.springframework.dao.TransientDataAccessException

private val log = LoggerFactory.getLogger("io.github.lkhun9311.gpuaas.controlapi.grpc.GrpcErrors")

/**
 * The gRPC status for a domain error; web/ErrorHandling is the same table for REST.
 * The domain exceptions carry no transport type, so this is the only place they meet gRPC codes.
 */
fun toStatus(e: Throwable): Status = when (e) {
    is StatusException -> e.status
    is InvalidRequestException -> Status.INVALID_ARGUMENT.withDescription(e.message)
    is NotFoundException -> Status.NOT_FOUND.withDescription(e.message)
    // The key exists and is known to the caller, but is no longer good: a state, not an absence.
    is KeyRevokedException -> Status.FAILED_PRECONDITION.withDescription(e.message)
    is TimeoutCancellationException -> Status.DEADLINE_EXCEEDED.withDescription("the server's call limit was reached")
    // A database that cannot be reached is the caller's cue to retry later, not a fault in the request.
    is DataAccessResourceFailureException, is TransientDataAccessException ->
        Status.UNAVAILABLE.withDescription("the ledger database is unavailable")
    // Anything else, including a domain exception this table has not learned, carries no description, so an
    // exception's text never reaches a caller.
    else -> Status.INTERNAL
}

/**
 * Runs blocking domain code for a handler: off the gRPC threads, under the server's call cap, with errors mapped.
 * runInterruptible makes a cancelled call interrupt the worker thread rather than leave it running to no one.
 */
suspend fun <T> domain(cap: Duration, block: () -> T): T {
    try {
        return withTimeout(cap.toMillis()) { runInterruptible(Dispatchers.IO) { block() } }
    } catch (e: TimeoutCancellationException) {
        throw StatusException(toStatus(e))
    } catch (e: kotlinx.coroutines.CancellationException) {
        // The caller went away or its deadline passed; the call is already closed, so there is nothing to map.
        throw e
    } catch (e: Exception) {
        val status = toStatus(e)
        if (status.code == Status.Code.INTERNAL) {
            log.error("gRPC call failed", e)
        }
        throw StatusException(status, null)
    }
}
