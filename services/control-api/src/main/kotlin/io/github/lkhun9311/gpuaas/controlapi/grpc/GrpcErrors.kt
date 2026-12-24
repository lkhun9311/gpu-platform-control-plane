package io.github.lkhun9311.gpuaas.controlapi.grpc

import io.github.lkhun9311.gpuaas.controlapi.error.InvalidRequestException
import io.github.lkhun9311.gpuaas.controlapi.error.NotFoundException
import io.github.lkhun9311.gpuaas.controlapi.key.KeyLimitException
import io.github.lkhun9311.gpuaas.controlapi.key.KeyRevokedException
import io.github.lkhun9311.gpuaas.controlapi.release.ClusterUnavailableException
import io.github.lkhun9311.gpuaas.controlapi.release.ConcurrentReleaseException
import io.github.lkhun9311.gpuaas.controlapi.release.ReleaseDeniedException
import io.github.lkhun9311.gpuaas.controlapi.release.ReleaseStateException
import io.github.lkhun9311.gpuaas.controlapi.release.ReleaseUnchangedException
import io.grpc.Status
import io.grpc.StatusException
import java.sql.SQLException
import kotlinx.coroutines.TimeoutCancellationException
import org.springframework.dao.DataAccessResourceFailureException
import org.springframework.dao.TransientDataAccessException
import org.springframework.transaction.CannotCreateTransactionException

/** query_canceled: what Postgres answers when statement_timeout, or a cancel request, stops a statement. */
const val STATEMENT_CANCELLED = "57014"

/** The SQLState of the first SQLException in the cause chain, wherever Spring or the pool wrapped it. */
fun sqlState(e: Throwable): String? =
    generateSequence(e) { it.cause.takeIf { c -> c !== it } }.filterIsInstance<SQLException>().firstOrNull()?.sqlState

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
    // No RPC issues a key today; the code is the one a full key set would map to.
    is KeyLimitException -> Status.RESOURCE_EXHAUSTED.withDescription(e.message)
    // The description is fixed, so a refusal tells nothing about the namespace or the object.
    is ReleaseDeniedException -> Status.PERMISSION_DENIED.withDescription("not permitted for this caller")
    is ReleaseStateException -> Status.FAILED_PRECONDITION.withDescription(e.message)
    is ReleaseUnchangedException -> Status.ALREADY_EXISTS.withDescription(e.message)
    is ConcurrentReleaseException -> Status.ABORTED.withDescription(e.message)
    is ClusterUnavailableException -> Status.UNAVAILABLE.withDescription(e.message)
    is TimeoutCancellationException -> Status.DEADLINE_EXCEEDED.withDescription("the server's call limit was reached")
    // Postgres cancelled the statement at the timeout DomainCalls set from the call's deadline.
    // It is matched before the transient branch below, because Spring translates it to a QueryTimeoutException, which
    // is transient, and a deadline is not an outage.
    else -> if (sqlState(e) == STATEMENT_CANCELLED) {
        Status.DEADLINE_EXCEEDED.withDescription("the call's deadline cancelled the database statement")
    } else {
        otherStatus(e)
    }
}

private fun otherStatus(e: Throwable): Status = when (e) {
    // A database that cannot be reached is the caller's cue to retry later, not a fault in the request.
    // DomainCalls opens a transaction before any statement, so a pool that cannot hand out a connection fails there
    // as CannotCreateTransactionException, which is not a DataAccessException.
    is DataAccessResourceFailureException, is TransientDataAccessException, is CannotCreateTransactionException ->
        Status.UNAVAILABLE.withDescription("the ledger database is unavailable")
    // Anything else, including a domain exception this table has not learned, carries no description, so an
    // exception's text never reaches a caller.
    else -> Status.INTERNAL
}
