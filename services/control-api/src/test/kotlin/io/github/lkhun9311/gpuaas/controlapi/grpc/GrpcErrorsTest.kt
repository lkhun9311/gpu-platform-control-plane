package io.github.lkhun9311.gpuaas.controlapi.grpc

import io.grpc.Status
import java.sql.SQLTransientConnectionException
import org.assertj.core.api.Assertions.assertThat
import org.junit.jupiter.api.Test
import org.springframework.jdbc.CannotGetJdbcConnectionException
import org.springframework.transaction.CannotCreateTransactionException

/**
 * A database that cannot hand out a connection must reach the caller as UNAVAILABLE, the retryable outage signal.
 *
 * The exceptions are built the way Spring raises them when the Hikari pool times out: DomainCalls runs every call in a
 * transaction, so the failure surfaces from the transaction manager rather than from JDBC.
 *
 * Mutation that turns this red: drop CannotCreateTransactionException from the UNAVAILABLE branch of toStatus.
 */
class GrpcErrorsTest {

    private val poolTimeout = SQLTransientConnectionException("HikariPool-1 - Connection is not available")

    @Test
    fun `a transaction that cannot get a connection is UNAVAILABLE`() {
        val e = CannotCreateTransactionException("Could not open JDBC Connection for transaction", poolTimeout)
        assertThat(toStatus(e).code).isEqualTo(Status.Code.UNAVAILABLE)
    }

    @Test
    fun `a plain jdbc connection failure is still UNAVAILABLE`() {
        val e = CannotGetJdbcConnectionException("Failed to obtain JDBC Connection", poolTimeout)
        assertThat(toStatus(e).code).isEqualTo(Status.Code.UNAVAILABLE)
    }
}
