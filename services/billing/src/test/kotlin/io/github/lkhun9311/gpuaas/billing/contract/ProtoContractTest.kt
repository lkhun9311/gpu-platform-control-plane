package io.github.lkhun9311.gpuaas.billing.contract

import com.google.protobuf.Descriptors
import io.github.lkhun9311.gpuaas.controlapi.grpc.v1.ControlApi
import org.assertj.core.api.Assertions.assertThat
import org.junit.jupiter.api.Test

/**
 * Billing's view of the control API contract, pinned.
 *
 * The stubs are generated from the control API's own .proto, so billing always compiles against the current file;
 * what compilation cannot catch is a change that keeps the code compiling but breaks the wire, such as a renumbered
 * field, a removed field billing never named, or a changed type.
 * The golden lists every field and RPC as it was when billing was written.
 * Each golden line must still be present, so a removal, a renumbering or a type change fails here; a new field or RPC is
 * an addition and passes.
 * buf breaking was not used because the repository pins no buf, and this needs nothing beyond the generated descriptors.
 */
class ProtoContractTest {

    @Test
    fun `no field or rpc billing was written against has been removed, renumbered or retyped`() {
        val golden = javaClass.getResource("/control-api-contract.txt")!!.readText().lines().filter { it.isNotBlank() && !it.startsWith("#") }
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
