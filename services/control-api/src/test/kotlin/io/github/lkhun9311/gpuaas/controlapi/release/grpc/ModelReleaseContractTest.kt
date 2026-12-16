package io.github.lkhun9311.gpuaas.controlapi.release.grpc

import com.google.protobuf.DescriptorProtos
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

    /**
     * A unary RPC turned client-streaming, or a server stream turned bidirectional, changes every generated client, so the
     * rendered line must differ between them.
     */
    @Test
    fun `a client stream renders differently from a unary request`() {
        val file = DescriptorProtos.FileDescriptorProto.newBuilder()
            .setName("probe.proto")
            .setPackage("probe")
            .addMessageType(DescriptorProtos.DescriptorProto.newBuilder().setName("M"))
            .addService(
                DescriptorProtos.ServiceDescriptorProto.newBuilder().setName("S")
                    .addMethod(method("Unary", client = false, server = false))
                    .addMethod(method("ClientStream", client = true, server = false))
                    .addMethod(method("ServerStream", client = false, server = true))
                    .addMethod(method("Bidi", client = true, server = true)),
            )
            .build()
        val rendered = render(Descriptors.FileDescriptor.buildFrom(file, emptyArray()))
            .filter { it.startsWith("rpc ") }
            .map { it.substringAfter("(") }
        assertThat(rendered).doesNotHaveDuplicates()
    }

    private fun method(name: String, client: Boolean, server: Boolean) = DescriptorProtos.MethodDescriptorProto.newBuilder()
        .setName(name).setInputType(".probe.M").setOutputType(".probe.M")
        .setClientStreaming(client).setServerStreaming(server)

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
                    val input = if (r.isClientStreaming) "stream " else ""
                    val output = if (r.isServerStreaming) "stream " else ""
                    out += "rpc ${s.fullName}.${r.name}($input${r.inputType.fullName}) returns ($output${r.outputType.fullName})"
                }
            }
            return out
        }
    }
}
