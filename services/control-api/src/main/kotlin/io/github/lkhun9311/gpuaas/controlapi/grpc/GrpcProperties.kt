package io.github.lkhun9311.gpuaas.controlapi.grpc

import java.time.Duration
import org.springframework.boot.context.properties.ConfigurationProperties

/**
 * The gRPC port's settings.
 *
 * @param enabled false starts no gRPC server, for a deployment that wants REST only
 * @param port 0 picks a free port, which the tests use so that parallel contexts do not collide
 * @param maxCallDuration the longest a unary call, or one page of a stream, may take when the caller set no shorter
 *     deadline
 */
@ConfigurationProperties(prefix = "control-api.grpc")
data class GrpcProperties(
    val enabled: Boolean = true,
    val port: Int = 9090,
    val maxCallDuration: Duration = Duration.ofSeconds(10),
)
