package io.github.lkhun9311.gpuaas.controlapi.release.kubernetes

import io.fabric8.kubernetes.api.model.Container as PodContainer
import io.fabric8.kubernetes.api.model.Pod
import io.fabric8.kubernetes.client.KubernetesClient
import io.fabric8.kubernetes.client.KubernetesClientException
import io.github.lkhun9311.gpuaas.controlapi.release.port.EnginePods
import io.github.lkhun9311.gpuaas.controlapi.release.port.EnginePods.Container
import io.github.lkhun9311.gpuaas.controlapi.release.port.EnginePods.EnginePod
import io.github.lkhun9311.gpuaas.controlapi.release.port.EnginePods.GivenFile
import java.time.Instant
import java.util.Optional
import org.springframework.stereotype.Component

/** The names the controller gives the container that serves: its own rendering's, and KServe's. */
private val SERVING_CONTAINERS = setOf("server", "kserve-container")

/** The init container that downloads a model (internal/controller/inference_modelfetch.go). */
private const val FETCHER = "model-fetch"

/** A Pod name: a DNS-1123 subdomain. */
private val POD_NAME = Regex("[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*")

private const val MAX_POD_NAME = 253

/** The field path of one annotation, as the downward API names it. */
private val ANNOTATION = Regex("metadata\\.annotations\\['([^']+)']")

/** Reads one Pod by name, and passes on its images, command lines, mount paths and annotations mounted as files, never its environment. */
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
            if (c == null) {
                Container.NONE
            } else {
                Container(
                    c.image.orEmpty(), imageId, c.command.orEmpty(), c.args.orEmpty(), files(pod, c),
                    c.volumeMounts.orEmpty().map { it.mountPath },
                )
            }
        return Optional.of(EnginePod(pod.metadata.uid.orEmpty(), read(serving, started?.imageID.orEmpty()), read(fetcher, "")))
    }

    /**
     * The files that are one annotation of the Pod each, mounted by themselves.
     * One in a mounted directory is left out, because the kubelet rewrites it there while the container runs.
     */
    private fun files(pod: Pod, c: PodContainer): Map<String, GivenFile> = c.volumeMounts.orEmpty().mapNotNull { m ->
        val items = pod.spec.volumes.orEmpty().firstOrNull { it.name == m.name }?.downwardAPI?.items.orEmpty()
        val field = items.singleOrNull { !m.subPath.isNullOrEmpty() && it.path == m.subPath }?.fieldRef?.fieldPath.orEmpty()
        ANNOTATION.matchEntire(field)?.let {
            val name = it.groupValues[1]
            m.mountPath to GivenFile(pod.metadata.annotations?.get(name).orEmpty(), doubt(pod, name))
        }
    }.toMap()

    /**
     * Why an annotation may not be what the Pod was created with, or empty.
     * The apiserver notes who set each field last and when, which is the only trace an edit leaves on the object.
     * It takes the note before it gives the object its creation time, so a later note is a later write.
     * Both times are whole seconds, so an edit in the second of the creation is told by its author instead:
     * the note of whoever created the Pod holds its containers too, which nobody else's does.
     */
    private fun doubt(pod: Pod, annotation: String): String {
        val written = pod.metadata.managedFields.orEmpty().filter { entry ->
            val metadata = entry.fieldsV1?.additionalProperties?.get("f:metadata") as? Map<*, *>
            (metadata?.get("f:annotations") as? Map<*, *>)?.containsKey("f:$annotation") == true
        }
        return try {
            val created = Instant.parse(pod.metadata.creationTimestamp)
            when {
                written.isEmpty() -> "the Pod's object does not say when the annotation behind it was written"
                written.any { Instant.parse(it.time).isAfter(created) } -> "the annotation behind it was written after the Pod was created"
                written.any { (it.fieldsV1.additionalProperties["f:spec"] as? Map<*, *>)?.containsKey("f:containers") != true } ->
                    "the annotation behind it was not written by whoever created the Pod"
                else -> ""
            }
        } catch (e: RuntimeException) {
            // A time that is missing or unreadable is one nobody can compare.
            "the Pod's object does not say when the annotation behind it was written"
        }
    }
}
