package io.github.lkhun9311.gpuaas.controlapi.release.grpc

import io.fabric8.kubernetes.api.model.GenericKubernetesResource
import io.fabric8.kubernetes.api.model.NamespaceBuilder
import io.fabric8.kubernetes.api.model.ObjectMetaBuilder
import io.fabric8.kubernetes.client.KubernetesClient
import io.github.lkhun9311.gpuaas.controlapi.release.kubernetes.GPU_QUOTA_POLICIES
import io.github.lkhun9311.gpuaas.controlapi.release.kubernetes.INFERENCE_DEPLOYMENTS

/**
 * One tenant's namespace and deployment on a fabric8 CRUD apiserver, and the parts of the cluster that are not under
 * test: the controller that reports a rollout, and a writer outside this API.
 */
class ReleaseCluster(private val client: KubernetesClient) {

    /** The namespace of team-a, whose admin is alice and whose viewer is victor in application-test.yaml. */
    fun tenant(tenant: String = "team-a", namespace: String = "serving-a") {
        client.namespaces().resource(
            NamespaceBuilder().withNewMetadata().withName(namespace)
                .addToLabels("platform.lkhun9311.github.io/tenant", tenant).endMetadata().build(),
        ).create()
        val p = GenericKubernetesResource()
        p.apiVersion = "platform.lkhun9311.github.io/v1"
        p.kind = "GPUQuotaPolicy"
        p.metadata = ObjectMetaBuilder().withName(tenant).build()
        p.additionalProperties["spec"] = mutableMapOf<String, Any?>("tenant" to tenant, "targetNamespace" to namespace)
        client.genericKubernetesResources(GPU_QUOTA_POLICIES).resource(p).create()
    }

    /**
     * A deployment serving stub://chat/r1 that no release call has written yet, Ready at its generation.
     *
     * @param owner the release owner its label names, or null for an object without the label
     */
    fun deployment(
        name: String = "chat",
        namespace: String = "serving-a",
        image: String = "engine:v1",
        owner: String? = "control-api",
    ) {
        val d = GenericKubernetesResource()
        d.apiVersion = "platform.lkhun9311.github.io/v1"
        d.kind = "InferenceDeployment"
        d.metadata = ObjectMetaBuilder().withName(name).withNamespace(namespace).build()
        owner?.let { d.metadata.labels = mutableMapOf(OWNER_LABEL to it) }
        d.additionalProperties["spec"] = mutableMapOf<String, Any?>(
            "model" to mutableMapOf("name" to "chat", "storageUri" to "stub://chat/r1"),
            "image" to image,
            "gpuCount" to 0,
            "replicas" to 1,
        )
        objects(namespace).resource(d).create()
        ready(name, namespace)
    }

    fun get(name: String = "chat", namespace: String = "serving-a"): GenericKubernetesResource =
        objects(namespace).withName(name).get()

    fun delete(name: String = "chat", namespace: String = "serving-a") {
        objects(namespace).withName(name).delete()
    }

    fun generation(name: String = "chat"): Long = get(name).metadata.generation

    fun uid(name: String = "chat"): String = get(name).metadata.uid

    fun serves(name: String = "chat"): String = serves(get(name))

    fun image(name: String = "chat"): String = image(get(name))

    @Suppress("UNCHECKED_CAST")
    fun serves(o: GenericKubernetesResource): String =
        ((o.additionalProperties["spec"] as Map<String, Any?>)["model"] as Map<String, Any?>)["storageUri"] as String

    @Suppress("UNCHECKED_CAST")
    fun image(o: GenericKubernetesResource): String = (o.additionalProperties["spec"] as Map<String, Any?>)["image"] as String

    /** Writes the object as something outside this API would. */
    fun edit(name: String = "chat", namespace: String = "serving-a", change: (GenericKubernetesResource) -> Unit) {
        val o = get(name, namespace)
        change(o)
        objects(namespace).resource(o).update()
    }

    @Suppress("UNCHECKED_CAST")
    fun editSpec(name: String = "chat", change: (MutableMap<String, Any?>) -> Unit) =
        edit(name) { change(it.additionalProperties["spec"] as MutableMap<String, Any?>) }

    /** The status the controller writes once the current generation has rolled out. */
    fun ready(name: String = "chat", namespace: String = "serving-a") = edit(name, namespace) {
        val gen = it.metadata.generation ?: 1L
        it.additionalProperties["status"] = mutableMapOf<String, Any?>(
            "phase" to "Ready",
            "observedGeneration" to gen,
            "readyReplicas" to 1,
            "conditions" to listOf(
                mapOf(
                    "type" to "Available", "status" to "True", "reason" to "MinimumReplicasAvailable",
                    "message" to "set by the test", "observedGeneration" to gen,
                    "lastTransitionTime" to "2026-12-22T00:00:00Z",
                ),
            ),
        )
    }

    private fun objects(namespace: String) =
        client.genericKubernetesResources(INFERENCE_DEPLOYMENTS).inNamespace(namespace)
}
