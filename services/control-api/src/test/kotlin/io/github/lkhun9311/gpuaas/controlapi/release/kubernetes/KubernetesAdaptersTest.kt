package io.github.lkhun9311.gpuaas.controlapi.release.kubernetes

import io.fabric8.kubernetes.api.model.GenericKubernetesResource
import io.fabric8.kubernetes.api.model.ObjectMetaBuilder
import io.fabric8.kubernetes.client.ConfigBuilder
import io.fabric8.kubernetes.client.KubernetesClient
import io.fabric8.kubernetes.client.KubernetesClientBuilder
import io.fabric8.kubernetes.client.server.mock.EnableKubernetesMockClient
import io.fabric8.kubernetes.client.server.mock.KubernetesMockServer
import io.github.lkhun9311.gpuaas.controlapi.release.ClusterUnavailableException
import io.github.lkhun9311.gpuaas.controlapi.release.ConcurrentReleaseException
import io.github.lkhun9311.gpuaas.controlapi.release.ModelRelease
import java.net.ServerSocket
import org.assertj.core.api.Assertions.assertThatThrownBy
import org.junit.jupiter.api.Test

/** The Kubernetes adapters' own failure translation, below the use case. */
@EnableKubernetesMockClient(crud = true)
class KubernetesAdaptersTest {

    lateinit var client: KubernetesClient

    /**
     * An apiserver that cannot be reached answers no HTTP status, and Fabric8 reports that as code -1.
     * It is an outage the caller may retry, so it must surface as ClusterUnavailableException and not as a fault.
     */
    @Test
    fun anUnreachableApiserverIsUnavailable() {
        // A port that was free a moment ago and has no listener, so the connection is refused.
        val port = ServerSocket(0).use { it.localPort }
        val config = ConfigBuilder().withMasterUrl("http://127.0.0.1:$port").withRequestRetryBackoffLimit(0)
            .withConnectionTimeout(2_000).build()
        KubernetesClientBuilder().withConfig(config).build().use { dead ->
            assertThatThrownBy { KubernetesInferenceDeployments(dead).find("serving-a", "chat") }
                .isInstanceOf(ClusterUnavailableException::class.java)
            assertThatThrownBy { KubernetesTenantNamespaces(dead).read() }
                .isInstanceOf(ClusterUnavailableException::class.java)
        }
    }

    /**
     * Another writer removes spec.engine between the read that decided the release and the write.
     * The write must be refused as a concurrent change, before the spec it re-reads is touched, rather than fail on
     * the engine it expected to find.
     */
    @Test
    fun aChangeBetweenReadAndWriteIsAConcurrentChange() {
        val d = GenericKubernetesResource()
        d.apiVersion = "platform.lkhun9311.github.io/v1"
        d.kind = "InferenceDeployment"
        d.metadata = ObjectMetaBuilder().withName("chat").withNamespace("serving-a").build()
        d.additionalProperties["spec"] = mutableMapOf<String, Any?>(
            "model" to mutableMapOf("name" to "chat", "storageUri" to "stub://chat/r1"),
            "image" to "engine:v1",
            "engine" to mutableMapOf("vllm" to mutableMapOf("profile" to "v0.27.1-a10g", "modelRevision" to "a".repeat(40))),
            "gpuCount" to 0,
            "replicas" to 1,
        )
        val objects = client.genericKubernetesResources(INFERENCE_DEPLOYMENTS).inNamespace("serving-a")
        objects.resource(d).create()
        val adapter = KubernetesInferenceDeployments(client)
        val read = adapter.find("serving-a", "chat").orElseThrow()

        val changed = objects.withName("chat").get()
        @Suppress("UNCHECKED_CAST")
        (changed.additionalProperties["spec"] as MutableMap<String, Any?>).remove("engine")
        objects.resource(changed).update()

        val next = ModelRelease("r2", "stub://chat/r2", "engine:v1", "b".repeat(40))
        assertThatThrownBy { adapter.write(read, next, read.serving()) }.isInstanceOf(ConcurrentReleaseException::class.java)
    }

    /**
     * An apiserver that throttles with 429 past the client's retries is busy, not broken: the pipeline should back off
     * and call again, so it surfaces as ClusterUnavailableException and not as a fault.
     */
    @Test
    fun aThrottlingApiserverIsUnavailable() {
        val busy = KubernetesMockServer(false)
        busy.init()
        try {
            busy.expect().get().withPath("/apis/platform.lkhun9311.github.io/v1/gpuquotapolicies")
                .andReturn(429, "{}").always()
            val config = ConfigBuilder().withMasterUrl(busy.url("/")).withRequestRetryBackoffLimit(0).build()
            KubernetesClientBuilder().withConfig(config).build().use { c ->
                assertThatThrownBy { KubernetesTenantNamespaces(c).read() }
                    .isInstanceOf(ClusterUnavailableException::class.java)
            }
        } finally {
            busy.destroy()
        }
    }
}
