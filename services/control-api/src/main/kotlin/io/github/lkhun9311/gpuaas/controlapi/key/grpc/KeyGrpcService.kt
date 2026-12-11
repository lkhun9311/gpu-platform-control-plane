package io.github.lkhun9311.gpuaas.controlapi.key.grpc

import io.github.lkhun9311.gpuaas.controlapi.grpc.CALLER
import io.github.lkhun9311.gpuaas.controlapi.grpc.GrpcProperties
import io.github.lkhun9311.gpuaas.controlapi.grpc.domain
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.KeyServiceGrpcKt
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.ResolveKeyRequest
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.ResolvedKey
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.resolvedKey
import io.github.lkhun9311.gpuaas.controlapi.key.port.ResolveKeyUseCase
import io.github.lkhun9311.gpuaas.controlapi.security.Caller

/** The gRPC adapter for [ResolveKeyUseCase]; the visibility and revocation rules are the use case's, not this class's. */
class KeyGrpcService(
    private val resolving: ResolveKeyUseCase,
    private val props: GrpcProperties,
) : KeyServiceGrpcKt.KeyServiceCoroutineImplBase() {

    override suspend fun resolveKey(request: ResolveKeyRequest): ResolvedKey {
        // The caller is read here, on the call's own context, before the work moves to another thread.
        val caller = CALLER.get().principal as Caller
        val key = domain(props.maxCallDuration) { resolving.resolve(caller, request.secret) }
        return resolvedKey {
            keyId = key.id().toString()
            tenantId = key.tenantId()
            scopes += key.scopes()
            version = key.version()
            keyPrefix = key.keyPrefix()
        }
    }
}
