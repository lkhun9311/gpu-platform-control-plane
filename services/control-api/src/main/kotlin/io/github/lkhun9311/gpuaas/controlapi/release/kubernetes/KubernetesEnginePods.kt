package io.github.lkhun9311.gpuaas.controlapi.release.kubernetes

import io.fabric8.kubernetes.api.model.Container as PodContainer
import io.fabric8.kubernetes.client.KubernetesClient
import io.fabric8.kubernetes.client.KubernetesClientException
import io.github.lkhun9311.gpuaas.controlapi.release.port.EnginePods
import io.github.lkhun9311.gpuaas.controlapi.release.port.EnginePods.Container
import io.github.lkhun9311.gpuaas.controlapi.release.port.EnginePods.EnginePod
import java.util.Optional
import org.springframework.stereotype.Component

/** The names the controller gives the container that serves: its own rendering's, and KServe's. */
private val SERVING_CONTAINERS = setOf("server", "kserve-container")

/** The init container that downloads a model (internal/controller/inference_modelfetch.go). */
private const val FETCHER = "model-fetch"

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
        // With both names in one Pod nobody can say which of them serves, so neither is taken.
        val serving = pod.spec?.containers.orEmpty().filter { it.name in SERVING_CONTAINERS }.singleOrNull()
        val fetcher = pod.spec?.initContainers.orEmpty().firstOrNull { it.name == FETCHER }
        val started = pod.status?.containerStatuses.orEmpty().firstOrNull { it.name == serving?.name }
        fun read(c: PodContainer?, imageId: String) =
            if (c == null) Container.NONE else Container(c.image.orEmpty(), imageId, c.command.orEmpty(), c.args.orEmpty())
        return Optional.of(EnginePod(pod.metadata.uid.orEmpty(), read(serving, started?.imageID.orEmpty()), read(fetcher, "")))
    }
}
