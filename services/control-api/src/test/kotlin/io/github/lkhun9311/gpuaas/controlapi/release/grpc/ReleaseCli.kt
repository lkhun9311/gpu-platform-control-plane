package io.github.lkhun9311.gpuaas.controlapi.release.grpc

import com.fasterxml.jackson.databind.ObjectMapper
import com.google.protobuf.MessageOrBuilder
import com.google.protobuf.util.JsonFormat
import io.github.lkhun9311.gpuaas.controlapi.grpc.AUTHORIZATION
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.ModelReleaseServiceGrpcKt.ModelReleaseServiceCoroutineStub
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.Release
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.createReleaseRequest
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.deploymentRef
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.releaseSpec
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.rollbackReleaseRequest
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.streamRolloutRequest
import io.grpc.ManagedChannel
import io.grpc.Metadata
import io.grpc.StatusException
import io.grpc.TlsChannelCredentials
import io.grpc.netty.shaded.io.grpc.netty.NettyChannelBuilder
import java.io.File
import java.time.Duration
import java.util.concurrent.TimeUnit
import kotlin.system.exitProcess
import kotlinx.coroutines.runBlocking

/**
 * The kind rehearsal's client for ModelReleaseService, run with ./gradlew releaseCli --args="...".
 *
 *   <host:port> create <namespace> <name> <release id> <storage uri> [<expected uid> <expected generation> [<operation id>]]
 *   <host:port> rollback <namespace> <name> [<expected uid> <expected generation> [<operation id>]]
 *   <host:port> stream <namespace> <name> <generation>
 *   <host:port> create-follow <namespace> <name> <release id> <storage uri> [<expected uid> <expected generation> [<operation id>]]
 *   <host:port> rollback-follow <namespace> <name> [<expected uid> <expected generation> [<operation id>]]
 *
 * The -follow verbs print the answer, then stream the generation it names from the same process.
 * A second process would start a JVM first, and a stub rollout can finish within that time, so its stream would see
 * only the end.
 *
 * The caller's signed token is read from RELEASE_CLI_TOKEN, so it is not on the command line for ps to show.
 * RELEASE_CLI_TENANT_KEY is the tenant's gateway key a stream sends, without which no rollout is reported READY.
 * RELEASE_CLI_MODEL_REVISION is the revision a create asks for, which a hub repository needs before a rollout can be READY.
 * RELEASE_CLI_CA_FILE names the CA that signed the server's certificate, and without it the JVM's trust store decides.
 * RELEASE_CLI_SERVER_NAME is the name the certificate must carry when it is not the host dialled.
 * Each answer, or each streamed message, is one JSON line on stdout.
 * A refusal is printed as {"error": CODE, "description": ...} and exits 3, so a script tells a refusal it expected from
 * a client that could not run, which exits 2.
 * It lives in the test source set so the service's image does not carry a client.
 */
fun main(args: Array<String>) {
    if (args.size < 4) {
        System.err.println("usage: <host:port> create|rollback|stream <namespace> <name> [...]")
        exitProcess(2)
    }
    val token = System.getenv("RELEASE_CLI_TOKEN") ?: run {
        System.err.println("RELEASE_CLI_TOKEN is not set")
        exitProcess(2)
    }
    val target = args[0]
    val headers = Metadata().apply { put(AUTHORIZATION, "Bearer $token") }
    val channel = releaseChannel(
        target,
        System.getenv("RELEASE_CLI_CA_FILE")?.let(::File),
        System.getenv("RELEASE_CLI_SERVER_NAME"),
    )
    val stub = ModelReleaseServiceCoroutineStub(channel)
    val printer = JsonFormat.printer().omittingInsignificantWhitespace().includingDefaultValueFields()
    val code = try {
        runBlocking {
            runVerb(
                stub, headers, args,
                tenantKey = System.getenv("RELEASE_CLI_TENANT_KEY") ?: "",
                revision = System.getenv("RELEASE_CLI_MODEL_REVISION") ?: "",
            ) { m ->
                println(printer.print(m))
                System.out.flush()
            }
        }
        0
    } catch (e: StatusException) {
        println(errorLine(e))
        3
    } catch (e: IllegalArgumentException) {
        System.err.println(e.message)
        2
    } finally {
        channel.shutdownNow().awaitTermination(5, TimeUnit.SECONDS)
    }
    exitProcess(code)
}

/**
 * A TLS channel that verifies the server's chain and its name.
 *
 * @param caFile the CA to trust and nothing beside it; null for the JVM's own trust store
 * @param serverName the name the certificate must carry when it is not the one dialled, as through a port-forward
 */
internal fun releaseChannel(target: String, caFile: File?, serverName: String?): ManagedChannel {
    val credentials = TlsChannelCredentials.newBuilder().apply { caFile?.let { trustManager(it) } }.build()
    return NettyChannelBuilder.forTarget(target, credentials).apply { serverName?.let { overrideAuthority(it) } }.build()
}

// The client sets its own deadlines, a little past the server's 10 s call and 5 min stream limits.
// The server's limits end the call on the server, and a port-forward that accepts the connection and then forwards
// nothing would keep that end from the client, which would then wait for ever and hold the rehearsal cluster.
internal val CALL_DEADLINE: Duration = Duration.ofSeconds(60)
internal val STREAM_DEADLINE: Duration = Duration.ofMinutes(6)

/**
 * Runs one verb with [args] laid out as for main, printing each answer through [print].
 * It is apart from main so a test can run it against a server that never answers.
 */
internal suspend fun runVerb(
    stub: ModelReleaseServiceCoroutineStub,
    headers: Metadata,
    args: Array<String>,
    callDeadline: Duration = CALL_DEADLINE,
    streamDeadline: Duration = STREAM_DEADLINE,
    tenantKey: String = "",
    revision: String = "",
    print: (MessageOrBuilder) -> Unit,
) {
    val (_, verb, namespace, name) = args
    // A deadline is fixed when the stub is made, so each call takes a fresh one and a follow does not inherit what
    // the create before it spent.
    fun call() = stub.withDeadlineAfter(callDeadline.toMillis(), TimeUnit.MILLISECONDS)
    fun stream() = stub.withDeadlineAfter(streamDeadline.toMillis(), TimeUnit.MILLISECONDS)
    val ref = deploymentRef {
        this.namespace = namespace
        this.name = name
    }
    // The write's UID goes with its generation, so an object deleted and created again before the first read is not
    // followed as this release.
    suspend fun follow(written: Release) = stream().streamRollout(
        streamRolloutRequest {
            deployment = ref
            generation = written.generation
            uid = written.uid
            tenantApiKey = tenantKey
        },
        headers,
    ).collect { print(it) }
    when (verb) {
        "create", "create-follow" -> {
            // Counted before any argument is read, so a missing one prints the usage and exits 2 rather than throwing.
            require(args.size == 6 || args.size in 8..9) {
                "usage: <host:port> $verb <namespace> <name> <release id> <storage uri> $EXPECTED_USAGE"
            }
            val expected = expected(args, 6)
            val r = call().createRelease(
                createReleaseRequest {
                    deployment = ref
                    release = releaseSpec {
                        releaseId = args[4]
                        storageUri = args[5]
                        modelRevision = revision
                    }
                    expected?.let {
                        expectedUid = it.uid
                        expectedGeneration = it.generation
                        operationId = it.operation
                    }
                },
                headers,
            )
            print(r)
            if (verb == "create-follow") {
                follow(r)
            }
        }
        "rollback", "rollback-follow" -> {
            require(args.size == 4 || args.size in 6..7) { "usage: <host:port> $verb <namespace> <name> $EXPECTED_USAGE" }
            val expected = expected(args, 4)
            val r = call().rollbackRelease(
                rollbackReleaseRequest {
                    deployment = ref
                    expected?.let {
                        uid = it.uid
                        generation = it.generation
                        operationId = it.operation
                    }
                },
                headers,
            )
            print(r)
            if (verb == "rollback-follow") {
                follow(r)
            }
        }
        "stream" -> {
            require(args.size == 5) { "usage: <host:port> $verb <namespace> <name> <generation>" }
            stream().streamRollout(
                streamRolloutRequest {
                    deployment = ref
                    generation = args[4].toLong()
                    tenantApiKey = tenantKey
                },
                headers,
            ).collect { print(it) }
        }
        else -> {
            System.err.println("unknown verb $verb")
            exitProcess(2)
        }
    }
}

private const val EXPECTED_USAGE = "[<expected uid> <expected generation> [<operation id>]]"

private class Expected(val uid: String, val generation: Long, val operation: String)

/**
 * The expected release given from [at] on, or null when none is.
 * The UID and generation come as a pair or not at all, because one without the other would be dropped and the write
 * sent unconditionally.
 * An empty UID or a generation below 1 is refused for the same reason: the service reads either as not given.
 */
private fun expected(args: Array<String>, at: Int): Expected? {
    if (args.size == at) {
        return null
    }
    require(args[at].isNotBlank()) { "the expected uid is empty; leave both out to write unconditionally" }
    val generation = args[at + 1].toLongOrNull() ?: 0
    require(generation > 0) { "the expected generation is not a positive number; leave both out to write unconditionally" }
    return Expected(args[at], generation, args.getOrElse(at + 2) { "" })
}

/** The refusal as one JSON line, which the rehearsal reads with jq. */
// A serializer escapes every control character, so a description over several lines still prints as one line.
internal fun errorLine(e: StatusException): String =
    ObjectMapper().writeValueAsString(mapOf("error" to e.status.code.name, "description" to (e.status.description ?: "")))
