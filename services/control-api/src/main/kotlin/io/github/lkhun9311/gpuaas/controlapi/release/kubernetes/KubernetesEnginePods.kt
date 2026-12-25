package io.github.lkhun9311.gpuaas.controlapi.release.kubernetes

import io.fabric8.kubernetes.client.KubernetesClient
import io.fabric8.kubernetes.client.KubernetesClientException
import io.github.lkhun9311.gpuaas.controlapi.release.port.EnginePods
import io.github.lkhun9311.gpuaas.controlapi.release.port.EnginePods.EnginePod
import io.github.lkhun9311.gpuaas.controlapi.release.port.EnginePods.Image
import java.util.Optional
import org.springframework.stereotype.Component

/** Reads one Pod by name, and passes on its images and command lines only, never its environment. */
@Component
class KubernetesEnginePods(private val client: KubernetesClient) : EnginePods {

    override fun find(namespace: String, name: String): Optional<EnginePod> {
        val pod = try {
            kube { client.pods().inNamespace(namespace).withName(name).get() }
        } catch (e: KubernetesClientException) {
            // A deployment upgraded without the new right is told so on the stream, instead of a bare INTERNAL.
            if (e.code == 403) {
                throw EnginePods.NotReadableException("the control API may not read Pods in $namespace, so what they run was not checked")
            }
            throw e
        } ?: return Optional.empty()
        val containers = pod.spec?.containers.orEmpty()
        val started = pod.status?.containerStatuses.orEmpty().associate { it.name to it.imageID.orEmpty() }
        return Optional.of(
            EnginePod(
                pod.metadata.uid.orEmpty(),
                containers.map { Image(it.image.orEmpty(), started[it.name].orEmpty()) },
                (containers + pod.spec?.initContainers.orEmpty()).flatMap { it.command.orEmpty() + it.args.orEmpty() },
            ),
        )
    }
}
