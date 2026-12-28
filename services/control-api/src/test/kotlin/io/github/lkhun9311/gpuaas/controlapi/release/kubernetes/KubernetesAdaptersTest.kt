package io.github.lkhun9311.gpuaas.controlapi.release.kubernetes

import com.fasterxml.jackson.databind.ObjectMapper
import io.fabric8.kubernetes.api.model.FieldsV1
import io.fabric8.kubernetes.api.model.GenericKubernetesResource
import io.fabric8.kubernetes.api.model.ManagedFieldsEntryBuilder
import io.fabric8.kubernetes.api.model.ObjectMetaBuilder
import io.fabric8.kubernetes.api.model.PodBuilder
import io.fabric8.kubernetes.client.ConfigBuilder
import io.fabric8.kubernetes.client.KubernetesClient
import io.fabric8.kubernetes.client.KubernetesClientBuilder
import io.fabric8.kubernetes.client.server.mock.EnableKubernetesMockClient
import io.fabric8.kubernetes.client.server.mock.KubernetesMockServer
import io.github.lkhun9311.gpuaas.controlapi.release.CallDeadline
import io.github.lkhun9311.gpuaas.controlapi.release.ClusterUnavailableException
import io.github.lkhun9311.gpuaas.controlapi.release.ConcurrentReleaseException
import io.github.lkhun9311.gpuaas.controlapi.release.ModelRelease
import io.github.lkhun9311.gpuaas.controlapi.release.port.EnginePods
import io.github.lkhun9311.gpuaas.controlapi.release.ReleaseOperation
import java.net.ServerSocket
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicInteger
import org.assertj.core.api.Assertions.assertThat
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
        assertThatThrownBy { adapter.write(read, next, read.serving(), null, "attempt-1") {} }.isInstanceOf(ConcurrentReleaseException::class.java)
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

    /** The name comes from another service's answer and goes into a request path, so one that is no Pod name is not sent. */
    @Test
    fun aPodNameThatIsNoneReachesNoApiserver() {
        val counting = KubernetesMockServer(false)
        counting.init()
        try {
            val config = ConfigBuilder().withMasterUrl(counting.url("/")).withRequestRetryBackoffLimit(0).build()
            KubernetesClientBuilder().withConfig(config).build().use { c ->
                for (bad in listOf("", "../secrets/x", "a/b", "a?b", "A", "-a", "a..b", "a".repeat(254))) {
                    assertThat(KubernetesEnginePods(c).find("serving-a", bad)).describedAs(bad).isEmpty()
                }
                assertThat(counting.requestCount).isZero()
                KubernetesEnginePods(c).find("serving-a", "chat-7d9f.a")
                assertThat(counting.requestCount).isEqualTo(1)
            }
        } finally {
            counting.destroy()
        }
    }

    /** Without the right to read Pods nothing can be verified, and the operator is told which right is missing. */
    @Test
    fun aPodThisApiMayNotReadIsNotReadableAndNotAbsent() {
        val forbidding = KubernetesMockServer(false)
        forbidding.init()
        try {
            forbidding.expect().get().withPath("/api/v1/namespaces/serving-a/pods/chat-a").andReturn(403, "{}").always()
            val config = ConfigBuilder().withMasterUrl(forbidding.url("/")).withRequestRetryBackoffLimit(0).build()
            KubernetesClientBuilder().withConfig(config).build().use { c ->
                assertThatThrownBy { KubernetesEnginePods(c).find("serving-a", "chat-a") }
                    .isInstanceOf(EnginePods.NotReadableException::class.java).hasMessageContaining("may not read Pods in serving-a")
            }
        } finally {
            forbidding.destroy()
        }
        assertThat(KubernetesEnginePods(client).find("serving-a", "chat-a")).isEmpty()
    }

    /**
     * A write the apiserver answers with 503 is not retried by the client.
     * The call runs under the RPC's deadline, and interrupting it stops the wait but not Fabric8's own scheduled
     * retries, so a retried update could land after the caller was told the deadline passed.
     */
    @Test
    fun aRefusedWriteIsNotRetriedByTheClient() {
        val busy = KubernetesMockServer(false)
        busy.init()
        try {
            val path = "/apis/platform.lkhun9311.github.io/v1/namespaces/serving-a/inferencedeployments/chat"
            val d = GenericKubernetesResource()
            d.apiVersion = "platform.lkhun9311.github.io/v1"
            d.kind = "InferenceDeployment"
            d.metadata = ObjectMetaBuilder().withName("chat").withNamespace("serving-a").withResourceVersion("7").build()
            d.additionalProperties["spec"] = mutableMapOf<String, Any?>(
                "model" to mutableMapOf("name" to "chat", "storageUri" to "stub://chat/r1"),
                "image" to "engine:v1",
                "replicas" to 1,
            )
            busy.expect().get().withPath(path).andReturn(200, d).always()
            busy.expect().put().withPath(path).andReturn(503, "{}").always()
            // Retries left on, with a short interval, so a client that retries would show it in the count below.
            val config = ConfigBuilder().withMasterUrl(busy.url("/")).withRequestRetryBackoffLimit(3)
                .withRequestRetryBackoffInterval(1).build()
            KubernetesClientBuilder().withConfig(config).build().use { c ->
                val adapter = KubernetesInferenceDeployments(c)
                val read = adapter.find("serving-a", "chat").orElseThrow()
                val before = busy.requestCount
                val next = ModelRelease("r2", "stub://chat/r2", "engine:v2", "")
                assertThatThrownBy { adapter.write(read, next, read.serving(), null, "attempt-1") {} }
                    .isInstanceOf(ClusterUnavailableException::class.java)
                // One GET re-reads the object, and one PUT is the write itself.
                assertThat(busy.requestCount - before).isEqualTo(2)
            }
        } finally {
            busy.destroy()
        }
    }

    /**
     * A write carries what is left of the call's deadline as its own HTTP timeout.
     * The deadline's interrupt stops only the wait for the write, so without that timeout a write still waiting for a
     * connection, or for an answer, runs on after the caller was told the deadline passed.
     * The apiserver here holds its answer for seconds, and the write must give up near the deadline, not then.
     */
    @Test
    fun aWriteGivesUpWithinTheCallsDeadline() {
        val busy = KubernetesMockServer(false)
        busy.init()
        try {
            val path = "/apis/platform.lkhun9311.github.io/v1/namespaces/serving-a/inferencedeployments/chat"
            val d = GenericKubernetesResource()
            d.apiVersion = "platform.lkhun9311.github.io/v1"
            d.kind = "InferenceDeployment"
            d.metadata = ObjectMetaBuilder().withName("chat").withNamespace("serving-a").withResourceVersion("7").build()
            d.additionalProperties["spec"] = mutableMapOf<String, Any?>(
                "model" to mutableMapOf("name" to "chat", "storageUri" to "stub://chat/r1"),
                "image" to "engine:v1",
                "replicas" to 1,
            )
            busy.expect().get().withPath(path).andReturn(200, d).always()
            busy.expect().put().delay(5, TimeUnit.SECONDS).withPath(path).andReturn(200, d).always()
            val config = ConfigBuilder().withMasterUrl(busy.url("/")).withRequestRetryBackoffLimit(0).build()
            KubernetesClientBuilder().withConfig(config).build().use { c ->
                val adapter = KubernetesInferenceDeployments(c)
                val read = adapter.find("serving-a", "chat").orElseThrow()
                val next = ModelRelease("r2", "stub://chat/r2", "engine:v2", "")
                val started = System.nanoTime()
                val deadline = started + TimeUnit.MILLISECONDS.toNanos(500)
                assertThatThrownBy { CallDeadline.within(deadline) { adapter.write(read, next, read.serving(), null, "attempt-1") {} } }
                val tookMillis = TimeUnit.NANOSECONDS.toMillis(System.nanoTime() - started)
                // Well under the apiserver's five seconds, with room for a slow test machine past the half second.
                assertThat(tookMillis).isLessThan(2_500)
            }
        } finally {
            busy.destroy()
        }
    }

    /**
     * A write the apiserver answers with 401 is not sent again with a refreshed token.
     * Fabric8's token interceptor resends a request after a 401 once it obtains a new token, outside the backoff
     * retries, and an interrupt at the RPC's deadline does not stop that resend either.
     */
    @Test
    fun anUnauthorizedWriteIsNotResentWithARefreshedToken() {
        val busy = KubernetesMockServer(false)
        busy.init()
        try {
            val path = "/apis/platform.lkhun9311.github.io/v1/namespaces/serving-a/inferencedeployments/chat"
            val d = GenericKubernetesResource()
            d.apiVersion = "platform.lkhun9311.github.io/v1"
            d.kind = "InferenceDeployment"
            d.metadata = ObjectMetaBuilder().withName("chat").withNamespace("serving-a").withResourceVersion("7").build()
            d.additionalProperties["spec"] = mutableMapOf<String, Any?>(
                "model" to mutableMapOf("name" to "chat", "storageUri" to "stub://chat/r1"),
                "image" to "engine:v1",
                "replicas" to 1,
            )
            busy.expect().get().withPath(path).andReturn(200, d).always()
            busy.expect().put().withPath(path).andReturn(401, "{}").once()
            busy.expect().put().withPath(path).andReturn(200, d).always()
            // A provider hands out a new token on every call, as a projected service account token does after rotation.
            val tokens = AtomicInteger()
            val config = ConfigBuilder().withMasterUrl(busy.url("/")).withRequestRetryBackoffLimit(0)
                .withOauthTokenProvider { "token-${tokens.incrementAndGet()}" }.build()
            KubernetesClientBuilder().withConfig(config).build().use { c ->
                val adapter = KubernetesInferenceDeployments(c)
                val read = adapter.find("serving-a", "chat").orElseThrow()
                while (busy.takeRequest(50, TimeUnit.MILLISECONDS) != null) {
                    // Drains the read.
                }
                val next = ModelRelease("r2", "stub://chat/r2", "engine:v2", "")
                assertThatThrownBy { adapter.write(read, next, read.serving(), null, "attempt-1") {} }
                val puts = mutableListOf<String?>()
                while (true) {
                    val req = busy.takeRequest(500, TimeUnit.MILLISECONDS) ?: break
                    if (req.method == "PUT") {
                        puts.add(req.getHeader("Authorization"))
                    }
                }
                // The one PUT carries the provider's token, so the writer kept the credentials and only the resend is gone.
                assertThat(puts).hasSize(1)
                assertThat(puts[0]).startsWith("Bearer token-")
            }
        } finally {
            busy.destroy()
        }
    }

    /**
     * A cancellation that arrives while the update is prepared sends nothing.
     * Fabric8 sends the request before it waits on anything interruptible, so the interrupt flag alone would not stop
     * an update the caller was already told had failed.
     */
    @Test
    fun aWriteInterruptedBeforeItIsSentSendsNothing() {
        val d = GenericKubernetesResource()
        d.apiVersion = "platform.lkhun9311.github.io/v1"
        d.kind = "InferenceDeployment"
        d.metadata = ObjectMetaBuilder().withName("chat").withNamespace("serving-a").build()
        d.additionalProperties["spec"] = mutableMapOf<String, Any?>(
            "model" to mutableMapOf("name" to "chat", "storageUri" to "stub://chat/r1"),
            "image" to "engine:v1",
            "replicas" to 1,
        )
        val objects = client.genericKubernetesResources(INFERENCE_DEPLOYMENTS).inNamespace("serving-a")
        objects.resource(d).create()
        val adapter = KubernetesInferenceDeployments(client)
        val read = adapter.find("serving-a", "chat").orElseThrow()
        val next = ModelRelease("r2", "stub://chat/r2", "engine:v1", "")
        try {
            // ClusterCalls reads an interrupt anywhere in the cause chain as the deadline, so that is what is asserted.
            assertThatThrownBy { adapter.write(read, next, read.serving(), null, "attempt-1") { Thread.currentThread().interrupt() } }
                .satisfies({ t -> assertThat(generateSequence(t) { it.cause }.any { it is InterruptedException }).isTrue() })
        } finally {
            // The flag is cleared so it does not reach the next test on this thread.
            Thread.interrupted()
        }
        assertThat(storageUriOf(objects.withName("chat").get())).isEqualTo("stub://chat/r1")
    }

    /**
     * The update a release sends is the one release-write.json holds.
     * The Go tests of config/policy/release-owned-fields.yaml send that file to a real apiserver as this API's identity, so
     * a field this adapter starts to write is seen there, and not first when admission refuses a release on a cluster.
     * After an intended change, the file is replaced by the update this test prints.
     */
    @Test
    fun theUpdateOfAReleaseIsTheOneTheAdmissionPolicyIsTestedWith() {
        val apiserver = KubernetesMockServer(false)
        apiserver.init()
        try {
            val path = "/apis/platform.lkhun9311.github.io/v1/namespaces/train-a/inferencedeployments/chat"
            // The CRD holds an engine's image to this digest, so the image changes by its registry.
            val digest = "@sha256:0a51ea5b4ae2dc5d81890e5173f54203d2a3ae0cfffe51b8fd2afd4391bfd967"
            val d = GenericKubernetesResource()
            d.apiVersion = "platform.lkhun9311.github.io/v1"
            d.kind = "InferenceDeployment"
            d.metadata = ObjectMetaBuilder().withName("chat").withNamespace("train-a").withResourceVersion("7")
                .withUid("00000000-0000-0000-0000-000000000001").withGeneration(1)
                .addToLabels("platform.lkhun9311.github.io/release-owner", "control-api").build()
            d.additionalProperties["spec"] = mutableMapOf<String, Any?>(
                "model" to mutableMapOf("name" to "chat", "storageUri" to "hf://example/one"),
                "image" to "registry.example/one/vllm$digest",
                "engine" to mutableMapOf("vllm" to mutableMapOf("profile" to "v0.27.1-a10g", "modelRevision" to "a".repeat(40))),
                "gpuClass" to "a10g",
                "gpuCount" to 1,
                "replicas" to 1,
            )
            apiserver.expect().get().withPath(path).andReturn(200, d).always()
            apiserver.expect().put().withPath(path).andReturn(200, d).always()
            val config = ConfigBuilder().withMasterUrl(apiserver.url("/")).withRequestRetryBackoffLimit(0).build()
            KubernetesClientBuilder().withConfig(config).build().use { c ->
                val adapter = KubernetesInferenceDeployments(c)
                val read = adapter.find("train-a", "chat").orElseThrow()
                val next = ModelRelease("r2", "hf://example/two", "registry.example/two/vllm$digest", "b".repeat(40))
                adapter.write(read, next, read.serving(), ReleaseOperation.Key("op-1", "c".repeat(64)), "attempt-1") {}
            }
            val sent = generateSequence { apiserver.takeRequest(500, TimeUnit.MILLISECONDS) }
                .first { it.method == "PUT" }.body.readUtf8()
            val json = ObjectMapper()
            val golden = javaClass.getResource("/release-write.json")!!.readText()
            assertThat(json.readTree(sent)).describedAs("the update as it is now sent:\n$sent").isEqualTo(json.readTree(golden))
        } finally {
            apiserver.destroy()
        }
    }

    /**
     * A Pod's annotation can be edited while the file made from it keeps what the engine read.
     * So its content counts only when the apiserver's note of its last writer is no younger than the Pod and is its creator's.
     */
    @Test
    fun anAnnotationMountedAsAFileCountsOnlyAsThePodWasCreatedWithIt() {
        val doubts = listOf("2026-12-28T00:00:00Z", "2026-12-28T00:00:01Z", null).map { at -> given(at, "model.json").doubt }
        assertThat(doubts[0]).isEmpty()
        assertThat(doubts[1]).contains("written after the Pod was created")
        assertThat(doubts[2]).contains("does not say when")
        // An edit in the second of the creation carries the same time, and only its author tells it apart.
        assertThat(given("2026-12-28T00:00:00Z", "model.json", byCreator = false).doubt).contains("not written by whoever created the Pod")
        assertThat(given("2026-12-28T00:00:00Z", "model.json").content).isEqualTo("{}")
    }

    /** The kubelet rewrites a file in a mounted directory, so what the object says of one is not what the engine read. */
    @Test
    fun anAnnotationInAMountedDirectoryIsNoFile() {
        assertThatThrownBy { given("2026-12-28T00:00:00Z", null) }.isInstanceOf(NoSuchElementException::class.java)
    }

    private fun given(at: String?, mountedAlone: String?, byCreator: Boolean = true): EnginePods.GivenFile {
        val apiserver = KubernetesMockServer(false)
        apiserver.init()
        try {
            val notes = at?.let {
                ManagedFieldsEntryBuilder().withTime(it).withFieldsV1(
                    FieldsV1().apply {
                        setAdditionalProperty("f:metadata", mapOf("f:annotations" to mapOf("f:example/m" to emptyMap<String, Any>())))
                        if (byCreator) setAdditionalProperty("f:spec", mapOf("f:containers" to emptyMap<String, Any>()))
                    },
                ).build()
            }
            val pod = PodBuilder().withNewMetadata().withName("chat-a").withNamespace("serving-a").withUid("u")
                .withCreationTimestamp("2026-12-28T00:00:00Z").addToAnnotations("example/m", "{}")
                .withManagedFields(listOfNotNull(notes)).endMetadata()
                .withNewSpec().addNewContainer().withName("server").withImage("engine:v1")
                .addNewVolumeMount().withName("v").withMountPath("/m/model.json").withSubPath(mountedAlone).endVolumeMount().endContainer()
                .addNewVolume().withName("v").withNewDownwardAPI().addNewItem().withPath("model.json")
                .withNewFieldRef("v1", "metadata.annotations['example/m']").endItem().endDownwardAPI().endVolume().endSpec().build()
            apiserver.expect().get().withPath("/api/v1/namespaces/serving-a/pods/chat-a").andReturn(200, pod).always()
            KubernetesClientBuilder().withConfig(ConfigBuilder().withMasterUrl(apiserver.url("/")).build()).build().use { c ->
                val serving = KubernetesEnginePods(c).find("serving-a", "chat-a").orElseThrow().serving
                assertThat(serving.mounts).containsExactly("/m/model.json")
                return serving.files.getValue("/m/model.json")
            }
        } finally {
            apiserver.destroy()
        }
    }

    @Suppress("UNCHECKED_CAST")
    private fun storageUriOf(o: GenericKubernetesResource): Any? =
        ((o.additionalProperties["spec"] as Map<String, Any?>)["model"] as Map<String, Any?>)["storageUri"]
}
