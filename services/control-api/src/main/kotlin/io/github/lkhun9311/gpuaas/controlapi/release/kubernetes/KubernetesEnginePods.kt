package io.github.lkhun9311.gpuaas.controlapi.release.kubernetes

import io.fabric8.kubernetes.api.model.Container
import io.fabric8.kubernetes.client.KubernetesClient
import io.fabric8.kubernetes.client.KubernetesClientException
import io.github.lkhun9311.gpuaas.controlapi.release.port.EnginePods
import io.github.lkhun9311.gpuaas.controlapi.release.port.EnginePods.EnginePod
import io.github.lkhun9311.gpuaas.controlapi.release.port.EnginePods.Image
import java.util.Optional
import org.springframework.stereotype.Component

/** The names the controller gives the container that serves: its own rendering's, and KServe's. */
private val SERVING_CONTAINERS = setOf("server", "kserve-container")

/** A Pod name: a DNS-1123 subdomain. */
private val POD_NAME = Regex("[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*")

private const val MAX_POD_NAME = 253

/** Reads one Pod by name, and passes on its image and command lines only, never its environment. */
@Component
class KubernetesEnginePods(private val client: KubernetesClient) : EnginePods {

    override fun find(namespace: String, name: String): Optional<EnginePod> {
        // The gateway names the Pod and the client puts the name into a request path, where a slash would reach another object.
        if (name.length > MAX_POD_NAME || !POD_NAME.matches(name)) {
            return Optional.empty()
        }
        val pod = try {
            kube { client.pods().inNamespace(namespace).withName(name).get() }
        } catch (e: KubernetesClientException) {
            // A deployment upgraded without the new right is told so on the stream, instead of a bare INTERNAL.
            if (e.code == 403) {
                throw EnginePods.NotReadableException("the control API may not read Pods in $namespace, so what they run was not checked")
            }
            throw e
        } ?: return Optional.empty()
        // Found by name and not by image, because a sidecar that runs the release's image serves nobody.
        val serving = pod.spec?.containers.orEmpty().firstOrNull { it.name in SERVING_CONTAINERS }
        val started = pod.status?.containerStatuses.orEmpty().firstOrNull { it.name == serving?.name }
        fun words(c: Container) = c.command.orEmpty() + c.args.orEmpty()
        return Optional.of(
            EnginePod(
                pod.metadata.uid.orEmpty(),
                Image(serving?.image.orEmpty(), started?.imageID.orEmpty()),
                serving?.let(::words).orEmpty(),
                pod.spec?.initContainers.orEmpty().flatMap(::words),
            ),
        )
    }
}
