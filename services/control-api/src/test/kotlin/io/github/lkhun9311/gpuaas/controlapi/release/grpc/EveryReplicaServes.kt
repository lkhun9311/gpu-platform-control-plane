package io.github.lkhun9311.gpuaas.controlapi.release.grpc

import io.github.lkhun9311.gpuaas.controlapi.release.RolloutStatus
import io.github.lkhun9311.gpuaas.controlapi.release.ServedCheck
import io.github.lkhun9311.gpuaas.controlapi.release.TenantApiKey
import io.github.lkhun9311.gpuaas.controlapi.release.port.ServedRevisionUseCase
import io.github.lkhun9311.gpuaas.controlapi.security.Caller

/** Replicas that serve whatever was released, for the tests of everything else; ServedRevisionTest runs the real check. */
object EveryReplicaServes : ServedRevisionUseCase {
    override fun check(caller: Caller?, namespace: String, name: String, at: RolloutStatus, tenantApiKey: TenantApiKey) =
        ServedCheck(ServedCheck.Verdict.MATCHES, "", true, emptyList())
}
