package io.github.lkhun9311.gpuaas.controlapi.release.grpc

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
import io.grpc.Metadata
import io.grpc.StatusException
import io.grpc.netty.shaded.io.grpc.netty.NettyChannelBuilder
import java.util.Base64
import java.util.concurrent.TimeUnit
import kotlin.system.exitProcess
import kotlinx.coroutines.runBlocking

/**
 * The kind rehearsal's client for ModelReleaseService, run with ./gradlew releaseCli --args="...".
 *
 *   <host:port> <user> create <namespace> <name> <release id> <storage uri>
 *   <host:port> <user> rollback <namespace> <name> [<expected uid> <expected generation>]
 *   <host:port> <user> stream <namespace> <name> <generation>
 *   <host:port> <user> create-follow <namespace> <name> <release id> <storage uri>
 *   <host:port> <user> rollback-follow <namespace> <name> [<expected uid> <expected generation>]
 *
 * The -follow verbs print the answer, then stream the generation it names from the same process.
 * A second process would start a JVM first, and a stub rollout can finish within that time, so its stream would see
 * only the end.
 *
 * The password is read from RELEASE_CLI_PASSWORD, so it is not on the command line for ps to show.
 * Each answer, or each streamed message, is one JSON line on stdout.
 * A refusal is printed as {"error": CODE, "description": ...} and exits 3, so a script tells a refusal it expected from
 * a client that could not run, which exits 2.
 * It lives in the test source set so the service's image does not carry a client.
 */
fun main(args: Array<String>) {
    if (args.size < 5) {
        System.err.println("usage: <host:port> <user> create|rollback|stream <namespace> <name> [...]")
        exitProcess(2)
    }
    val password = System.getenv("RELEASE_CLI_PASSWORD") ?: run {
        System.err.println("RELEASE_CLI_PASSWORD is not set")
        exitProcess(2)
    }
    val (target, user, verb, namespace, name) = args
    val headers = Metadata().apply {
        put(AUTHORIZATION, "Basic " + Base64.getEncoder().encodeToString("$user:$password".toByteArray()))
    }
    val channel = NettyChannelBuilder.forTarget(target).usePlaintext().build()
    val stub = ModelReleaseServiceCoroutineStub(channel)
    val ref = deploymentRef {
        this.namespace = namespace
        this.name = name
    }
    val printer = JsonFormat.printer().omittingInsignificantWhitespace().includingDefaultValueFields()
    fun print(m: MessageOrBuilder) {
        println(printer.print(m))
        System.out.flush()
    }
    // The write's UID goes with its generation, so an object deleted and created again before the first read is not
    // followed as this release.
    suspend fun follow(written: Release) = stub.streamRollout(
        streamRolloutRequest {
            deployment = ref
            generation = written.generation
            uid = written.uid
        },
        headers,
    ).collect { print(it) }
    val code = try {
        runBlocking {
            when (verb) {
                "create", "create-follow" -> {
                    val r = stub.createRelease(
                        createReleaseRequest {
                            deployment = ref
                            release = releaseSpec {
                                releaseId = args[5]
                                storageUri = args[6]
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
                    // The expected UID and generation come as a pair or not at all, because one without the other would
                    // be dropped and the rollback sent unconditionally.
                    if (args.size != 5 && args.size != 7) {
                        System.err.println("usage: <host:port> <user> $verb <namespace> <name> [<expected uid> <expected generation>]")
                        exitProcess(2)
                    }
                    val r = stub.rollbackRelease(
                        rollbackReleaseRequest {
                            deployment = ref
                            if (args.size >= 7) {
                                uid = args[5]
                                generation = args[6].toLong()
                            }
                        },
                        headers,
                    )
                    print(r)
                    if (verb == "rollback-follow") {
                        follow(r)
                    }
                }
                "stream" -> stub.streamRollout(
                    streamRolloutRequest {
                        deployment = ref
                        generation = args[5].toLong()
                    },
                    headers,
                ).collect { print(it) }
                else -> {
                    System.err.println("unknown verb $verb")
                    exitProcess(2)
                }
            }
        }
        0
    } catch (e: StatusException) {
        val desc = (e.status.description ?: "").replace("\\", "\\\\").replace("\"", "\\\"")
        println("""{"error":"${e.status.code}","description":"$desc"}""")
        3
    } finally {
        channel.shutdownNow().awaitTermination(5, TimeUnit.SECONDS)
    }
    exitProcess(code)
}
