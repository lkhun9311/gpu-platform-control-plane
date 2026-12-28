package io.github.lkhun9311.gpuaas.controlapi.release.grpc

import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.CreateReleaseRequest
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.ModelReleaseServiceGrpcKt.ModelReleaseServiceCoroutineImplBase
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.ModelReleaseServiceGrpcKt.ModelReleaseServiceCoroutineStub
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.Release
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.RolloutStatus
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.StreamRolloutRequest
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.release
import com.fasterxml.jackson.databind.ObjectMapper
import io.grpc.Metadata
import io.grpc.Status
import io.grpc.StatusException
import io.grpc.inprocess.InProcessChannelBuilder
import io.grpc.inprocess.InProcessServerBuilder
import java.time.Duration
import kotlinx.coroutines.awaitCancellation
import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.flow.flow
import kotlinx.coroutines.runBlocking
import kotlinx.coroutines.withTimeout
import org.assertj.core.api.Assertions.assertThat
import org.assertj.core.api.Assertions.assertThatThrownBy
import org.junit.jupiter.api.Test

/** The rehearsal client's own deadlines, against a server that accepts each call and never answers it. */
class ReleaseCliTest {

    /** The revision the last create asked for. */
    private var asked = ""

    /** Answers a create at once, so a follow reaches the stream, and leaves every stream open. */
    private val silent = object : ModelReleaseServiceCoroutineImplBase() {
        override suspend fun createRelease(request: CreateReleaseRequest): Release {
            if (request.release.releaseId == "hang") awaitCancellation()
            asked = request.release.modelRevision
            return release {
                generation = 2
                uid = "u-1"
            }
        }

        override fun streamRollout(request: StreamRolloutRequest): Flow<RolloutStatus> = flow { awaitCancellation() }
    }

    @Test
    fun aCreateSendsTheRevisionItWasGiven() {
        // Without it a hub repository names no commit, and its rollout could never be proven.
        val name = InProcessServerBuilder.generateName()
        val server = InProcessServerBuilder.forName(name).addService(silent).build().start()
        val channel = InProcessChannelBuilder.forName(name).build()
        try {
            runBlocking {
                runVerb(
                    ModelReleaseServiceCoroutineStub(channel), Metadata(),
                    arrayOf("in-process", "create", "ns", "d", "r2", "hf://org/model"), revision = "0123abcd",
                ) {}
            }
        } finally {
            channel.shutdownNow()
            server.shutdownNow()
        }
        assertThat(asked).isEqualTo("0123abcd")
    }

    // No server answers this name, so a call that reaches it fails as UNAVAILABLE rather than as a refusal.
    private val unusedChannel = InProcessChannelBuilder.forName("no-server").build()

    private fun statusOfVerb(vararg verbArgs: String): Status.Code {
        val name = InProcessServerBuilder.generateName()
        val server = InProcessServerBuilder.forName(name).addService(silent).build().start()
        val channel = InProcessChannelBuilder.forName(name).build()
        try {
            val args = arrayOf("in-process", *verbArgs)
            val short = Duration.ofMillis(300)
            // The outer bound turns a client without a deadline into a failed test rather than a hung build.
            return runBlocking {
                withTimeout(10_000) {
                    try {
                        runVerb(ModelReleaseServiceCoroutineStub(channel), Metadata(), args, short, short) {}
                        Status.Code.OK
                    } catch (e: StatusException) {
                        e.status.code
                    }
                }
            }
        } finally {
            channel.shutdownNow()
            server.shutdownNow()
        }
    }

    @Test
    fun aCallTheServerNeverAnswersEndsAtTheClientDeadline() {
        assertThat(statusOfVerb("create", "serving-a", "chat", "hang", "stub://chat/r2"))
            .isEqualTo(Status.Code.DEADLINE_EXCEEDED)
    }

    /** The follow gets its own deadline, so the create's spent budget does not cut it short or leave it unbounded. */
    @Test
    fun aFollowTheServerNeverEndsEndsAtTheClientDeadline() {
        assertThat(statusOfVerb("create-follow", "serving-a", "chat", "r2", "stub://chat/r2"))
            .isEqualTo(Status.Code.DEADLINE_EXCEEDED)
    }

    /** A description over several lines, as an apiserver's validation message can be, still prints as one JSON line. */
    @Test
    fun aRefusalPrintsAsOneJsonLine() {
        val line = errorLine(StatusException(Status.INVALID_ARGUMENT.withDescription("spec.image: Invalid value\n\tbad \"tag\"")))
        assertThat(line).doesNotContain("\n")
        val parsed = ObjectMapper().readTree(line)
        assertThat(parsed["error"].asText()).isEqualTo("INVALID_ARGUMENT")
        assertThat(parsed["description"].asText()).isEqualTo("spec.image: Invalid value\n\tbad \"tag\"")
    }

    /**
     * An expected UID or generation given but empty would be read by the service as not given, and the rollback would
     * run unconditionally, so the client refuses it before calling.
     * Leaving both out is the one way to roll back without the check.
     */
    @Test
    fun anEmptyRollbackPreconditionIsRefusedBeforeTheCall() {
        for (pair in listOf(arrayOf("", "3"), arrayOf("u-1", "0"), arrayOf(" ", "-1"))) {
            assertThatThrownBy {
                runBlocking {
                    runVerb(ModelReleaseServiceCoroutineStub(unusedChannel), Metadata(),
                        arrayOf("in-process", "rollback", "serving-a", "chat", *pair)) {}
                }
            }.describedAs(pair.joinToString()).isInstanceOf(IllegalArgumentException::class.java)
        }
    }

    /**
     * Runs [verbArgs] with an argument missing and returns the refusal.
     * The channel reaches no server, so a call that got made would fail as UNAVAILABLE instead of this refusal.
     */
    private fun refusalOf(vararg verbArgs: String): Throwable? {
        var thrown: Throwable? = null
        try {
            runBlocking {
                runVerb(ModelReleaseServiceCoroutineStub(unusedChannel), Metadata(), arrayOf("in-process", *verbArgs)) {}
            }
        } catch (e: Throwable) {
            thrown = e
        }
        return thrown
    }

    // main prints an IllegalArgumentException's message and exits 2, so each case must be one that starts with usage.
    private fun assertUsageRefusal(verb: String, vararg rest: String) {
        assertThat(refusalOf(verb, *rest))
            .describedAs("$verb ${rest.joinToString(" ")}")
            .isInstanceOf(IllegalArgumentException::class.java)
            .hasMessageStartingWith("usage: <host:port> $verb <namespace> <name>")
    }

    @Test
    fun aCreateWithAnArgumentMissingPrintsItsUsage() {
        assertUsageRefusal("create", "serving-a", "chat")
        assertUsageRefusal("create", "serving-a", "chat", "r2")
        assertUsageRefusal("create", "serving-a", "chat", "r2", "stub://chat/r2", "u-1")
    }

    @Test
    fun aCreateFollowWithAnArgumentMissingPrintsItsUsage() {
        assertUsageRefusal("create-follow", "serving-a", "chat")
        assertUsageRefusal("create-follow", "serving-a", "chat", "r2")
    }

    @Test
    fun aStreamWithoutItsGenerationPrintsItsUsage() {
        assertUsageRefusal("stream", "serving-a", "chat")
    }

    @Test
    fun aRollbackWithHalfItsPreconditionPrintsItsUsage() {
        assertUsageRefusal("rollback", "serving-a", "chat", "u-1")
    }

    @Test
    fun aRollbackFollowWithHalfItsPreconditionPrintsItsUsage() {
        assertUsageRefusal("rollback-follow", "serving-a", "chat", "u-1")
    }
}
