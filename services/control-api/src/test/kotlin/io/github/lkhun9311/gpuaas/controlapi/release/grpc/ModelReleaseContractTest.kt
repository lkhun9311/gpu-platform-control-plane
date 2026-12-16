package io.github.lkhun9311.gpuaas.controlapi.release.grpc

import com.google.protobuf.Descriptors
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.ControlApi
import org.assertj.core.api.Assertions.assertThat
import org.junit.jupiter.api.Test

/**
 * The ModelReleaseService wire contract, pinned from the generated descriptors.
 *
 * A release pipeline holds a generated client, so a change that still compiles here can still break it on the wire:
 * a renumbered field, a retyped one, or an enum value moved to another number.
 * Each golden line must be present, so those fail; an added field or RPC is not a break and passes.
 * Enum values are rendered as well as fields, because a pipeline branches on the rollout state's number.
 *
 * Mutation that turns this red: renumber RolloutStatus.state, or move ROLLOUT_STATE_READY to another number.
 */
class ModelReleaseContractTest {

    @Test
    fun `no release rpc, field or rollout state has been removed, renumbered or retyped`() {
        val golden = javaClass.getResource("/model-release-contract.txt")!!.readText().lines()
            .filter { it.isNotBlank() && !it.startsWith("#") }
        val now = render(ControlApi.getDescriptor())

        assertThat(golden).isNotEmpty()
        assertThat(now).describedAs("the contract as it now stands:\n" + now.joinToString("\n")).containsAll(golden)
    }

    companion object {
        fun render(file: Descriptors.FileDescriptor): List<String> {
            val out = ArrayList<String>()
            for (m in file.messageTypes) {
                for (f in m.fields) {
                    val type = when (f.type) {
                        Descriptors.FieldDescriptor.Type.MESSAGE -> f.messageType.fullName
                        Descriptors.FieldDescriptor.Type.ENUM -> f.enumType.fullName
                        else -> f.type.name.lowercase()
                    }
                    val label = if (f.isRepeated) "repeated " else if (f.hasPresence() && f.containingOneof != null) "optional " else ""
                    out += "field ${m.name}.${f.name} = ${f.number} $label$type"
                }
            }
            for (e in file.enumTypes) {
                for (v in e.values) {
                    out += "enum ${e.fullName}.${v.name} = ${v.number}"
                }
            }
            for (s in file.services) {
                for (r in s.methods) {
                    val stream = if (r.isServerStreaming) "stream " else ""
                    out += "rpc ${s.fullName}.${r.name}(${r.inputType.fullName}) returns ($stream${r.outputType.fullName})"
                }
            }
            return out
        }
    }
}
