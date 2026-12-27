package io.github.lkhun9311.gpuaas.controlapi.release.kubernetes

import com.fasterxml.jackson.core.JsonParser
import com.fasterxml.jackson.databind.DeserializationFeature
import com.fasterxml.jackson.databind.ObjectMapper
import com.fasterxml.jackson.databind.SerializationFeature
import io.fabric8.kubernetes.api.model.GenericKubernetesResource
import io.fabric8.kubernetes.client.Config
import io.fabric8.kubernetes.client.ConfigBuilder
import io.fabric8.kubernetes.client.KubernetesClient
import io.fabric8.kubernetes.client.KubernetesClientBuilder
import io.fabric8.kubernetes.client.KubernetesClientException
import io.fabric8.kubernetes.client.RequestConfigBuilder
import io.fabric8.kubernetes.client.http.HttpClient
import io.fabric8.kubernetes.client.http.HttpResponse
import io.fabric8.kubernetes.client.utils.HttpClientUtils
import io.fabric8.kubernetes.client.utils.TokenRefreshInterceptor
import io.fabric8.kubernetes.client.dsl.base.ResourceDefinitionContext
import io.github.lkhun9311.gpuaas.controlapi.error.InvalidRequestException
import io.github.lkhun9311.gpuaas.controlapi.error.NotFoundException
import io.github.lkhun9311.gpuaas.controlapi.release.AvailableCondition
import io.github.lkhun9311.gpuaas.controlapi.release.CallDeadline
import io.github.lkhun9311.gpuaas.controlapi.release.ClusterUnavailableException
import io.github.lkhun9311.gpuaas.controlapi.release.ConcurrentReleaseException
import io.github.lkhun9311.gpuaas.controlapi.release.DeploymentState
import io.github.lkhun9311.gpuaas.controlapi.release.DeploymentState.Engine
import io.github.lkhun9311.gpuaas.controlapi.release.ModelRelease
import io.github.lkhun9311.gpuaas.controlapi.release.ModelReleaseService
import io.github.lkhun9311.gpuaas.controlapi.release.ReleaseOperation
import io.github.lkhun9311.gpuaas.controlapi.release.ReleaseStateException
import io.github.lkhun9311.gpuaas.controlapi.release.RolloutStatus
import io.github.lkhun9311.gpuaas.controlapi.release.UpdateRefusedException
import io.github.lkhun9311.gpuaas.controlapi.release.port.InferenceDeployments
import io.github.lkhun9311.gpuaas.controlapi.release.port.TenantNamespaces
import jakarta.annotation.PreDestroy
import java.security.MessageDigest
import java.time.Instant
import java.util.HexFormat
import java.util.Optional
import org.springframework.stereotype.Component

/** The API group of api/v1 (groupversion_info.go). */
const val PLATFORM_GROUP = "platform.lkhun9311.github.io"

/** The release this API last wrote into the spec, as JSON. */
const val RELEASE_ANNOTATION = "$PLATFORM_GROUP/release"

/** The rollback target this API keeps, as JSON; absent when there is none. */
const val PREVIOUS_RELEASE_ANNOTATION = "$PLATFORM_GROUP/previous-release"

/** The last writes this API made, with their operation IDs and attempts, oldest first, and the UID of the object, as JSON. */
const val OPERATIONS_ANNOTATION = "$PLATFORM_GROUP/release-operations"

/** Hexadecimal digits of a record's digest that tell the writes to one object apart. */
private const val MARK_LENGTH = 16

/** How many operations the object remembers; a setting, not a measurement. */
private const val MAX_OPERATIONS = 16

/** No object has generation 0, so it stands for an operation whose outcome the object no longer shows. */
private const val UNKNOWN_GENERATION = 0L

/** What the apiserver allows all keys and values of an object's annotations together (TotalAnnotationSizeLimitB). */
private const val MAX_ANNOTATION_BYTES = 256L * 1024

/**
 * What the history leaves free for annotations that admission adds to the update; a setting, not a measurement.
 * The annotations policy and injection webhooks write are names, hashes and small documents, and the apiserver's own
 * kubectl.kubernetes.io/last-applied-configuration is there before the history is measured.
 * A webhook that adds more costs a second update and not the release.
 */
private const val ADMISSION_ROOM = 16 * 1024

/** The operations take at most an eighth of that, so they do not crowd out what other tools write later. */
private const val MAX_OPERATIONS_BYTES = 32 * 1024

/** The annotation Argo CD 3.x writes on every object it tracks. */
const val ARGO_TRACKING_ANNOTATION = "argocd.argoproj.io/tracking-id"

/** The label Argo CD 2.x writes on every object it tracks, its default tracking method. */
const val ARGO_INSTANCE_LABEL = "app.kubernetes.io/instance"

/** The port the controller serves on when spec.port is unset (servingPort in inferencedeployment_controller.go). */
private const val DEFAULT_SERVING_PORT = 8080

/** The label the tenant bundle (config/tenant/bundle.yaml.tmpl) puts on the namespace it makes for a tenant. */
const val TENANT_LABEL = "$PLATFORM_GROUP/tenant"

val INFERENCE_DEPLOYMENTS: ResourceDefinitionContext = ResourceDefinitionContext.Builder()
    .withGroup(PLATFORM_GROUP).withVersion("v1").withKind("InferenceDeployment").withPlural("inferencedeployments")
    .withNamespaced(true).build()

val GPU_QUOTA_POLICIES: ResourceDefinitionContext = ResourceDefinitionContext.Builder()
    .withGroup(PLATFORM_GROUP).withVersion("v1").withKind("GPUQuotaPolicy").withPlural("gpuquotapolicies")
    .withNamespaced(false).build()

/**
 * InferenceDeployments read and written as untyped objects.
 * The Go types are the schema's only definition, so no Java model is generated beside them to drift; the fields read
 * here are the few a release touches and the status the controller writes.
 */
@Component
class KubernetesInferenceDeployments(private val client: KubernetesClient) : InferenceDeployments {

    // Trailing content after the first value is an error, so two records run together are not read as the first one.
    // A field given twice is an error too, so the record is not read as whichever value came last.
    private val json = ObjectMapper().enable(DeserializationFeature.FAIL_ON_TRAILING_TOKENS)
        .enable(JsonParser.Feature.STRICT_DUPLICATE_DETECTION)

    private val canonical = ObjectMapper().enable(SerializationFeature.ORDER_MAP_ENTRIES_BY_KEYS)

    // Writes go through a client that does not retry.
    // Fabric8 schedules a 429 or 5xx retry on its own executor, and interrupting the caller at the RPC deadline does
    // not cancel it, so a retried update could land after the caller was told the release did not happen.
    // Its token interceptor resends a request answered 401 once it has a new token, outside those retries, with the
    // same effect, so the writer's own HTTP client carries a token interceptor that never resends.
    // That interceptor still refreshes the token before a request is sent, so a rotated token does not fail every write.
    // Reads keep the shared client's retries and resends, because a late read changes nothing.
    private val writer: KubernetesClient = writerFor(client)

    @PreDestroy
    fun close() {
        writer.close()
    }

    override fun find(namespace: String, name: String): Optional<DeploymentState> =
        Optional.ofNullable(kube { resource(namespace, name).get() }?.let { toState(it) })

    override fun write(
        read: DeploymentState,
        current: ModelRelease,
        previous: ModelRelease?,
        operation: ReleaseOperation.Key?,
        attempt: String,
        beforeUpdate: Runnable,
    ): DeploymentState {
        val obj = kube { resource(read.namespace, read.name).get() }
        // A change since the deciding read is refused here, before the spec is touched, because the spec may no longer
        // hold what the decision assumed, such as the engine a revision is written into.
        // The update below still carries the version read, which covers a change after this point.
        if (obj == null || obj.metadata.resourceVersion != read.version) {
            // The caller's namespace check runs first, so a tenant that lost the namespace during this read is refused
            // the same way whether the object was deleted or changed, and learns neither.
            beforeUpdate.run()
            if (obj == null) {
                throw NotFoundException("InferenceDeployment ${read.namespace}/${read.name} not found")
            }
            throw ConcurrentReleaseException("the InferenceDeployment changed while the release was written; read it again")
        }
        // The write carries the version that was read, not the one just fetched, so a change in between is refused by
        // the apiserver rather than overwritten.
        obj.metadata.resourceVersion = read.version
        val spec = obj.map("spec")
        spec.map("model")["storageUri"] = current.storageUri
        spec["image"] = current.image
        if (current.modelRevision.isNotEmpty()) {
            spec.map("engine").map(if (read.engine == Engine.TRITON) "triton" else "vllm")["modelRevision"] = current.modelRevision
        }
        val annotations = obj.metadata.annotations ?: HashMap<String, String>().also { obj.metadata.annotations = it }
        // The model name goes beside the recorded release, so a rollback can tell that the route it serves was renamed.
        // The object's UID goes beside it too, so a copy of these annotations on another object is not read as history.
        // So does the generation this update gives the object: the caller writes only a spec that differs, and the
        // apiserver raises the generation by one for each spec change.
        // A guess that turns out wrong reads as an outside edit, which refuses a rollback rather than allowing one.
        val plain =
            encode(
                current,
                (spec["model"] as? Map<*, *>)?.get("name") as? String,
                runtimeConfig(spec),
                obj.metadata.uid,
                (obj.metadata.generation ?: 0L) + 1,
            )
        annotations[RELEASE_ANNOTATION] = plain
        if (previous == null) {
            annotations.remove(PREVIOUS_RELEASE_ANNOTATION)
        } else {
            annotations[PREVIOUS_RELEASE_ANNOTATION] = encode(previous)
        }
        // The list is always written from what was read as this object's own, so one copied from another object does not stay.
        // It takes only the room every other annotation leaves.
        // The operations read are written with the generation worked out from that read, which was the last chance to
        // see the object as the newest of them left it.
        annotations.remove(OPERATIONS_ANNOTATION)
        val newest = newEntry(operation, attempt, read, spec, current, previous)
        val smallest = smallestHistory(read, newest.takeIf { operation != null })
        val history = try {
            history(read, newest, operation != null, roomForOperations(annotations))
        } catch (e: ReleaseStateException) {
            // It names the object's generation, which a tenant that lost the namespace during this read must not learn.
            beforeUpdate.run()
            throw e
        }
        // Admission can turn this write into no change, and what serves is then still what was read, under its name.
        // That name is for this API's own answers, so it takes only the room that the release and the history leave.
        val withStanding = withStanding(plain, read, previous, attempt)
        val left = roomFor(annotations) - (history?.let { OPERATIONS_ANNOTATION.length + it.toByteArray().size } ?: 0)
        if (withStanding.toByteArray().size - plain.toByteArray().size <= left) {
            annotations[RELEASE_ANNOTATION] = withStanding
        }
        return try {
            send(read, obj, history, beforeUpdate)
        } catch (e: TooManyAnnotationsException) {
            // Admission added more than the room that was left for it.
            // The refusal is definite, so sending again cannot apply the release twice, and what is left out this time is
            // only what neither a retry nor a release needs.
            if (history == smallest && annotations[RELEASE_ANNOTATION] == plain) {
                throw tooManyAnnotations(e, operation, smallest)
            }
            annotations[RELEASE_ANNOTATION] = plain
            try {
                send(read, obj, smallest, beforeUpdate)
            } catch (again: TooManyAnnotationsException) {
                throw tooManyAnnotations(again, operation, smallest)
            }
        }
    }

    /**
     * What the caller is told when even the smallest history does not fit.
     * Where a record is on the update it is the object that has no room for it; where none is, the annotations are too
     * long by themselves.
     */
    private fun tooManyAnnotations(
        e: TooManyAnnotationsException,
        operation: ReleaseOperation.Key?,
        smallest: String?,
    ): RuntimeException = when {
        operation != null -> notRemembered("the apiserver refused it, ${e.message}")
        smallest != null -> ReleaseStateException(
            "nothing was written: the object's annotations leave no room beside the operations it still has to remember " +
                "(${e.message}); remove annotations first",
        )
        else -> InvalidRequestException(e.message)
    }

    private fun notRemembered(why: String) = ReleaseStateException(
        "operation_id cannot be remembered on this object, and nothing was written: $why; release without an " +
            "operation_id, or make room first",
    )

    /** Sends the update once with this history on it; the checks before it are made again for every update sent. */
    private fun send(
        read: DeploymentState,
        obj: GenericKubernetesResource,
        history: String?,
        beforeUpdate: Runnable,
    ): DeploymentState {
        if (history == null) {
            obj.metadata.annotations.remove(OPERATIONS_ANNOTATION)
        } else {
            obj.metadata.annotations[OPERATIONS_ANNOTATION] = history
        }
        beforeUpdate.run()
        // Fabric8 sends the update before it waits on anything that notices an interrupt, so a cancellation that
        // arrived while the update was prepared is checked here, the last point at which nothing has been sent.
        if (Thread.currentThread().isInterrupted) {
            throw InterruptedException("the call was cancelled before the update was sent")
        }
        val sender = boundedWriter()
        val written = try {
            kube { sender.genericKubernetesResources(INFERENCE_DEPLOYMENTS).inNamespace(read.namespace).resource(obj).update() }
        } catch (e: KubernetesClientException) {
            throw when {
                e.code == 409 ->
                    ConcurrentReleaseException("the InferenceDeployment changed while the release was written; read it again")
                e.code == 404 -> NotFoundException("InferenceDeployment ${read.namespace}/${read.name} not found")
                e.code == 422 && refusesAnnotations(e) ->
                    TooManyAnnotationsException(e.status?.message ?: "the object's annotations are too long")
                // The CRD's own validation, such as the pattern on modelRevision, refused the spec the caller asked for.
                e.code == 400 || e.code == 422 -> InvalidRequestException(e.status?.message ?: "the apiserver refused the release")
                // A right this service lacks, or a webhook that denies the update: a fault to its caller, and a refusal all
                // the same.
                // A timeout or throttling is not, because the request may still be worked on or was never judged.
                e.code in 401..499 && e.code != 408 && e.code != 429 -> UpdateRefusedException(e)
                else -> e
            }
        }
        return toState(written)
    }

    /** The apiserver names the field and the reason when ValidateAnnotations finds the annotations too long. */
    private fun refusesAnnotations(e: KubernetesClientException): Boolean =
        e.status?.details?.causes.orEmpty().any { it.field == "metadata.annotations" && it.reason == "FieldValueTooLong" }

    private class TooManyAnnotationsException(override val message: String) : RuntimeException(message)

    /**
     * The writer with what is left of the call's deadline as the update's own HTTP timeout.
     * Fabric8 waits for the update with a plain future.get(), and an interrupt there only stops the wait: the future is
     * not cancelled, and Vert.x goes on acquiring a connection and sending the request.
     * The request's timeout is what Vert.x itself enforces, both on getting a connection and on waiting for an answer,
     * so a request not sent by the deadline is never sent.
     * A request already sent may still be applied after the caller gave up, which no client can take back, and that
     * is what DEADLINE_EXCEEDED tells a caller of a call that changes state: read the object to learn the outcome.
     */
    private fun boundedWriter(): KubernetesClient {
        val remaining = CallDeadline.remainingMillis()
        if (remaining.isEmpty) {
            return writer
        }
        if (remaining.asLong == 0L) {
            throw InterruptedException("the call's deadline passed before the update was sent")
        }
        val config = writer.configuration.requestConfig
        val timeout = minOf(remaining.asLong, config.requestTimeout.toLong().takeIf { it > 0 } ?: Long.MAX_VALUE)
        return writer.newClient(
            RequestConfigBuilder(config).withRequestRetryBackoffLimit(0).withRequestTimeout(timeout.toInt()).build(),
        ).adapt(KubernetesClient::class.java)
    }

    private fun resource(namespace: String, name: String) =
        client.genericKubernetesResources(INFERENCE_DEPLOYMENTS).inNamespace(namespace).withName(name)

    private fun toState(o: GenericKubernetesResource): DeploymentState {
        val spec: Map<*, *> = o.mapOrNull("spec") ?: emptyMap<String, Any?>()
        val blocks = (spec["engine"] as? Map<*, *>)
        val vllm = blocks?.get("vllm") as? Map<*, *>
        val triton = blocks?.get("triton") as? Map<*, *>
        val engine = when {
            blocks == null -> Engine.NONE
            vllm != null && triton == null -> Engine.VLLM
            triton != null && vllm == null -> Engine.TRITON
            else -> Engine.OTHER
        }
        val revision = ((vllm ?: triton)?.takeIf { engine != Engine.OTHER }?.get("modelRevision") as? String).orEmpty()
        val specRelease = ModelRelease(
            "",
            ((spec["model"] as? Map<*, *>)?.get("storageUri") as? String).orEmpty(),
            (spec["image"] as? String).orEmpty(),
            revision,
        )
        // A manifest exported from another object and applied again keeps its annotations, but not its UID.
        // History recorded on that object did not precede anything on this one, so it is read as absent, and a record
        // written before the UID was recorded is read the same way, because it cannot show whose it was.
        val all = o.metadata.annotations.orEmpty()
        val uid = o.metadata.uid.orEmpty()
        val annotations = if (uid.isNotEmpty() && recordedUid(all[RELEASE_ANNOTATION]) == uid) all else emptyMap()
        val generation = o.metadata.generation ?: 0
        val unnamed = revisionInRuntime(annotations[RELEASE_ANNOTATION])
        val previous = decode(annotations[PREVIOUS_RELEASE_ANNOTATION])?.onRevision(unnamed)
        val status: Map<*, *> = o.mapOrNull("status") ?: emptyMap<String, Any?>()
        val available = (status["conditions"] as? List<*>).orEmpty().filterIsInstance<Map<*, *>>()
            .firstOrNull { it["type"] == "Available" }
            ?.let {
                AvailableCondition(
                    it["status"] as? String ?: "",
                    it["reason"] as? String ?: "",
                    it["message"] as? String ?: "",
                    (it["observedGeneration"] as? Number)?.toLong() ?: 0,
                )
            }
        fun state(operations: List<ReleaseOperation>) = DeploymentState(
            o.metadata.namespace,
            o.metadata.name,
            o.metadata.resourceVersion,
            specRelease,
            decode(annotations[RELEASE_ANNOTATION])?.onRevision(unnamed),
            previous,
            engine,
            ((spec["model"] as? Map<*, *>)?.get("manifestSHA256") as? String).orEmpty(),
            argoMarker(o),
            o.metadata.labels?.get(ModelReleaseService.OWNER_LABEL),
            fixedZero(spec),
            ((spec["model"] as? Map<*, *>)?.get("name") as? String).orEmpty(),
            recordedModelName(annotations[RELEASE_ANNOTATION]),
            runtimeConfig(spec),
            recordedRuntime(annotations[RELEASE_ANNOTATION]),
            recordedGeneration(annotations[RELEASE_ANNOTATION]),
            standingName(annotations[RELEASE_ANNOTATION], specRelease, previous, generation, unnamed),
            recordMark(all[RELEASE_ANNOTATION], generation),
            recordedAttempt(annotations[RELEASE_ANNOTATION]).orEmpty(),
            operations,
            o.metadata.deletionTimestamp != null,
            RolloutStatus(
                generation,
                (status["observedGeneration"] as? Number)?.toLong() ?: 0,
                status["phase"] as? String ?: "",
                (status["readyReplicas"] as? Number)?.toInt() ?: 0,
                available,
                o.metadata.uid.orEmpty(),
            ),
        )
        // The operations are read against the rest of the state, which says what serves now and under which name.
        // Their annotation carries the UID itself, so it is read also where admission took the release annotation away.
        return state(decodeOperations(all[OPERATIONS_ANNOTATION], uid, Live(spec, state(emptyList()), unnamed)))
    }

    /**
     * Argo CD 2.x, which the bootstrap installs (chart 7.7.0), tracks by the app.kubernetes.io/instance label, and 3.x
     * by the tracking-id annotation.
     * The label is also written by other tools that sync from a source, and they revert an edit too, so it refuses as
     * well.
     */
    private fun argoMarker(o: GenericKubernetesResource): String? {
        o.metadata.annotations?.get(ARGO_TRACKING_ANNOTATION)?.let { return "annotation $ARGO_TRACKING_ANNOTATION" }
        o.metadata.labels?.get(ARGO_INSTANCE_LABEL)?.let { return "label $ARGO_INSTANCE_LABEL=$it" }
        return null
    }

    /** The controller's replicaTarget reads spec.replicas only when no autoscaler and no external owner sets it. */
    private fun fixedZero(spec: Map<*, *>): Boolean =
        spec["autoscaling"] == null && spec["replicasOwner"] != "External" && (spec["replicas"] as? Number)?.toInt() == 0

    private fun recordedModelName(value: String?): String? = try {
        (value?.let { json.readValue(it, Any::class.java) } as? Map<*, *>)?.get("modelName") as? String
    } catch (e: Exception) {
        null
    }

    private fun recordedUid(value: String?): String? = try {
        (value?.let { json.readValue(it, Any::class.java) } as? Map<*, *>)?.get("uid") as? String
    } catch (e: Exception) {
        null
    }

    /**
     * The release record with a note of what was serving when it was written: the generation, and a digest of the release
     * with its name.
     * The name itself is not repeated where the rollback target already holds it, because release names have no bound
     * and two of them can take most of what the apiserver allows.
     * The attempt makes the record of each write its own, which is what [recordMark] tells writes apart by.
     */
    private fun withStanding(record: String, read: DeploymentState, previous: ModelRelease?, attempt: String): String {
        val serving = read.serving()
        val note = mapOf("generation" to read.status.generation, "digest" to digest(fields(serving)), "attempt" to attempt) +
            if (previous?.id == serving.id) emptyMap() else mapOf("id" to serving.id)
        return json.writeValueAsString(json.readValue(record, Map::class.java) + ("standing" to note))
    }

    /**
     * The name of the release that serves, when the last release call left the generation where it found it.
     * It is used only when the digest shows that it is the name this very model had, so a name or a model that somebody
     * changed in an annotation gives no name rather than a wrong one.
     */
    private fun standingName(record: String?, serves: ModelRelease, previous: ModelRelease?, now: Long, unnamed: String): String = try {
        val note = (record?.let { json.readValue(it, Any::class.java) } as? Map<*, *>)?.get("standing") as? Map<*, *>
        val name = note?.get("id") as? String ?: previous?.id
        name?.takeIf {
            (note?.get("generation") as? Number)?.toLong() == now && note["digest"] in digests(serves.named(it), unnamed)
        }.orEmpty()
    } catch (e: Exception) {
        ""
    }

    /** The digests a standing release can have been noted under: a record from before Triton's revision was one left it out. */
    private fun digests(r: ModelRelease, unnamed: String) =
        listOfNotNull(r, ModelRelease(r.id, r.storageUri, r.image, "").takeIf { unnamed.isNotEmpty() }).map { digest(fields(it)) }

    /**
     * What a write leaves behind even where it had no room for its entry: a short digest of the release annotation,
     * which every accepted write replaces.
     * An object with the mark that a call read has accepted no release call since then.
     * It is empty where that does not hold: a record without its attempt that already names the next generation would be
     * written again byte for byte by the same release.
     */
    private fun recordMark(record: String?, now: Long): String {
        if (record == null) {
            return "none"
        }
        return if (recordedAttempt(record) == null && recordedGeneration(record) > now) {
            ""
        } else {
            digest(mapOf("record" to record)).take(MARK_LENGTH)
        }
    }

    private fun recordedAttempt(record: String?): String? = try {
        val m = record?.let { json.readValue(it, Any::class.java) } as? Map<*, *>
        (m?.get("standing") as? Map<*, *>)?.get("attempt") as? String
    } catch (e: Exception) {
        null
    }

    private fun recordedGeneration(value: String?): Long = try {
        ((value?.let { json.readValue(it, Any::class.java) } as? Map<*, *>)?.get("generation") as? Number)?.toLong() ?: 0L
    } catch (e: Exception) {
        0L
    }

    /**
     * The bytes the operations may take beside the other annotations, counted as the apiserver counts them.
     * Admission may add annotations after this is measured, so [ADMISSION_ROOM] is left free for it.
     */
    private fun roomForOperations(others: Map<String, String>): Int =
        (roomFor(others) - OPERATIONS_ANNOTATION.length).coerceIn(0, MAX_OPERATIONS_BYTES.toLong()).toInt()

    /** What the annotations leave of the apiserver's limit and of the room kept for admission; negative when nothing. */
    private fun roomFor(annotations: Map<String, String>): Long = MAX_ANNOTATION_BYTES - ADMISSION_ROOM -
        annotations.entries.sumOf { it.key.toByteArray().size.toLong() + it.value.toByteArray().size }

    /**
     * Whether forgetting the operation could let its retry through.
     * A retry carries the generation the operation was decided on, so it is stale once the object is past that one.
     * At the live generation only the record stands between the retry and a second write, because admission can turn a
     * release into no change and let the same release through later.
     * A write without an operation ID has no retry to refuse.
     */
    private fun needed(o: ReleaseOperation, read: DeploymentState): Boolean =
        o.key != null && o.from == read.status.generation

    /**
     * The history this write leaves on the object, in at most [room] bytes, or null when it is empty.
     *
     * Operations whose retry is stale anyway go first, the oldest before the others.
     * Those that are still needed are never forgotten; when they do not fit they keep their ID and lose their result, so
     * a retry is refused as unknown and not written again.
     * If the new operation does not fit even then, it is refused before anything is sent, because its caller asked for at
     * most once and a write that is not remembered cannot give that.
     * A write without an operation ID asks for nothing of the kind: it is not refused here, and the needed IDs, a few KiB
     * at most, then take from the room left for admission.
     * Its own entry is only the audit trail's evidence, and gives way before the result of any needed operation.
     */
    private fun history(read: DeploymentState, written: Map<String, Any?>, named: Boolean, room: Int): String? {
        val older = read.operations.toMutableList()
        var newest: Map<String, Any?>? = written
        while (true) {
            val value = encodeHistory(read, older, newest)
            if (value == null || older.size + (if (newest == null) 0 else 1) <= MAX_OPERATIONS && value.toByteArray().size <= room) {
                return value
            }
            val stale = older.indexOfFirst { !needed(it, read) }
            val whole = older.indexOfFirst { it.current != null }
            when {
                stale >= 0 -> older.removeAt(stale)
                newest != null && !named -> newest = null
                whole >= 0 -> older[whole] = older[whole].withoutResult()
                newest == null -> return value
                older.size >= MAX_OPERATIONS ->
                    throw notRemembered("generation ${read.status.generation} already holds $MAX_OPERATIONS operations")
                else -> throw notRemembered("its annotations leave no room for the record")
            }
        }
    }

    /** The least a write may leave behind: the operations that are still needed, by their IDs, and a new one that has an ID. */
    private fun smallestHistory(read: DeploymentState, newest: Map<String, Any?>?): String? =
        encodeHistory(read, read.operations.filter { needed(it, read) }.map { it.withoutResult() }, newest)

    private fun encodeHistory(read: DeploymentState, older: List<ReleaseOperation>, newest: Map<String, Any?>?): String? =
        (older.map(::entry) + listOfNotNull(newest)).takeIf { it.isNotEmpty() }
            ?.let { json.writeValueAsString(mapOf("uid" to read.status.uid, "operations" to it)) }

    private fun entry(o: ReleaseOperation): Map<String, Any?> = mapOf(
        "id" to o.key?.id,
        "request" to o.key?.request,
        "attempt" to o.attempt,
        "after" to o.after,
        "from" to o.from,
        "generation" to o.generation,
        "current" to o.current?.let(::fields),
        "previous" to o.previous?.let(::fields),
    )

    /**
     * The entry of the write that carries it, which cannot name the generation that write makes.
     * The apiserver raises the generation only when the spec that admission lets through differs from the stored one,
     * and that is known after the entry is written.
     * So it holds what is certain, the generation the write is conditional on and a digest of the whole spec it sends,
     * and [observed] reads the rest off the object as it is found.
     */
    private fun newEntry(
        key: ReleaseOperation.Key?,
        attempt: String,
        read: DeploymentState,
        sentSpec: Map<*, *>,
        current: ModelRelease,
        previous: ModelRelease?,
    ): Map<String, Any?> = entry(
        ReleaseOperation(key, attempt, read.recordMark, read.status.generation, UNKNOWN_GENERATION, current, previous),
    ) - "generation" + mapOf("sent" to digest(sentSpec))

    /** The spec as one string of 64 characters; keys are sorted, so two equal specs always give the same one. */
    private fun digest(spec: Map<*, *>): String = HexFormat.of()
        .formatHex(MessageDigest.getInstance("SHA-256").digest(canonical.writeValueAsBytes(spec)))

    /**
     * What one read of the object shows of the write that last changed it.
     *
     * @param spec the whole spec, of which the state holds only the release fields
     * @param unnamed the revision the write's own record holds in its runtime, as [revisionInRuntime] reads it
     */
    private class Live(val spec: Map<*, *>, val state: DeploymentState, val unnamed: String) {
        val generation: Long = state.status.generation
    }

    /**
     * What the newest operation left on the object, answered only where the object proves it.
     *
     * At the generation the write started from, the write was accepted and changed no spec, and nothing has since: any
     * spec change would have raised the generation.
     * What serves is then the release that served before it, under that one's name and not under the name that was sent.
     * At the next one, the live spec must be the whole spec that was sent, and the object must record the release under
     * the name that was sent, or its readers would be told another name than the caller.
     * A part of it proves nothing, because an edit can contain that part and change something else.
     * So a release that admission rewrote is unknown as well, since the object does not say whether admission or a later
     * edit made the difference.
     *
     * One case passes that this write did not make: admission turned it into no change, and an edit then stored exactly
     * the spec it had sent, every field of it.
     * That is harmless, and nothing on the object could tell it apart.
     * The generation in the answer holds precisely the deployment this operation asked for, so a caller that follows it
     * follows the rollout of its own request, and nothing it did not ask for is reported as its release.
     */
    private fun observed(m: Map<*, *>, sent: ModelRelease, live: Live): Pair<Long, ModelRelease> {
        val from = (m["from"] as Number).toLong()
        return when {
            // The rollback target is part of the answer, and only this API writes it, so another one is not this write's.
            previous(m)?.onRevision(live.unnamed) != live.state.previous -> UNKNOWN_GENERATION to sent
            live.generation == from -> from to live.state.serving()
            live.generation == from + 1 && m["sent"] == digest(live.spec) && live.state.serving() == sent -> from + 1 to sent
            else -> UNKNOWN_GENERATION to sent
        }
    }

    /**
     * A list with any part this API would not have written is read as no list at all.
     * Answering a retry from an edited record would report a release that never happened.
     * Whoever edits it takes the memory with it, as a webhook that strips it does.
     */
    private fun decodeOperations(value: String?, uid: String, live: Live): List<ReleaseOperation> = try {
        val history = value?.let { json.readValue(it, Any::class.java) } as? Map<*, *>
        // A copy of another object carries that one's operations, and none of them was done here.
        val own = history?.takeIf { uid.isNotEmpty() && it["uid"] == uid }
        (own?.get("operations") as List<*>?).orEmpty().map {
            val m = it as Map<*, *>
            require(m.containsKey("current")) { "no current release" }
            val recorded = m["current"]?.let { c -> release(c as Map<*, *>) ?: error("a current release that is not whole") }
            // A later write by this API stored what it observed, and that generation's content cannot change any more.
            val (generation, current) = (m["generation"] as Number?)?.let { g -> g.toLong() to recorded }
                ?: observed(m, recorded?.onRevision(live.unnamed) ?: error("a new operation without its release"), live)
            require(current != null || generation == UNKNOWN_GENERATION) { "a known generation without its release" }
            ReleaseOperation(
                (m["id"] as String?)?.let { id -> ReleaseOperation.Key(id, m["request"] as String) },
                m["attempt"] as String? ?: "",
                m["after"] as String? ?: "",
                (m["from"] as Number).toLong(),
                generation,
                current,
                previous(m).let { p -> if (m["generation"] == null) p?.onRevision(live.unnamed) else p },
            )
        }
    } catch (e: Exception) {
        emptyList()
    }

    /** The kept rollback target, which an operation that kept none holds as an explicit null. */
    private fun previous(m: Map<*, *>): ModelRelease? {
        require(m.containsKey("previous")) { "no previous release" }
        val p = m["previous"] ?: return null
        return release(p as Map<*, *>) ?: error("a previous release that is not whole")
    }

    private fun fields(r: ModelRelease) =
        mapOf("id" to r.id, "storageUri" to r.storageUri, "image" to r.image, "modelRevision" to r.modelRevision)

    private fun encode(
        r: ModelRelease,
        modelName: String? = null,
        runtime: String? = null,
        uid: String? = null,
        generation: Long? = null,
    ): String = json.writeValueAsString(
        fields(r)
            .plus(
                listOfNotNull(
                    modelName?.let { "modelName" to it },
                    runtime?.let { "runtime" to it },
                    uid?.let { "uid" to it },
                    generation?.let { "generation" to it },
                ),
            ),
    )

    // A record written before the runtime was recorded, or by a deployment with neither field, holds none.
    // That reads as none, so such a record still serves a deployment with neither and never one that sets either.
    private fun recordedRuntime(value: String?): String = try {
        ((value?.let { json.readValue(it, Any::class.java) } as? Map<*, *>)?.get("runtime") as? String).orEmpty()
    } catch (e: Exception) {
        ""
    }

    /**
     * The Triton revision a record holds in its runtime, or empty.
     * A record written before that revision was part of a release holds it there alone and gives the release none.
     * No release could change it then, so the one there is also the revision of the kept release written beside it.
     */
    private fun revisionInRuntime(record: String?): String = try {
        val runtime = (record?.let { json.readValue(it, Any::class.java) } as? Map<*, *>)?.get("runtime") as? String
        val engine = (runtime?.let { json.readValue(it, Any::class.java) } as? Map<*, *>)?.get("engine") as? Map<*, *>
        ((engine?.get("triton") as? Map<*, *>)?.get("modelRevision") as? String).orEmpty()
    } catch (e: Exception) {
        ""
    }

    private fun ModelRelease.onRevision(unnamed: String) =
        if (modelRevision.isEmpty() && unnamed.isNotEmpty()) ModelRelease(id, storageUri, image, unnamed) else this

    /**
     * The spec fields besides the release's own that shape how the release runs: spec.engine without vLLM's model
     * revision, which the release fields compare on their own, and spec.admission, whose HoldCap mode adds the cap, as
     * vllmArgs in internal/controller/inference_engine.go reads them; and the serving port and GPU count, which set the
     * Pods' probes and devices.
     * A port the controller reads as 8080 and a GPU count of 0 are left out, so a record written before they were
     * recorded still matches a spec that kept them there.
     * Triton's revision stays in it, although the release has it as well, because that is the form the stored records have.
     * They are written with sorted keys, so the same configuration always gives the same string.
     */
    private fun runtimeConfig(spec: Map<*, *>): String {
        val runtime = mutableMapOf<String, Any?>()
        (spec["engine"] as? Map<*, *>)?.let { engine ->
            val copy = canonical.convertValue(engine, Map::class.java).toMutableMap()
            (copy["vllm"] as? Map<*, *>)?.let { copy["vllm"] = it.toMutableMap().apply { remove("modelRevision") } }
            runtime["engine"] = copy
        }
        spec["admission"]?.let { runtime["admission"] = it }
        // servingPort in the controller reads 0 or an absent port as 8080.
        val port = (spec["port"] as? Number)?.toInt()?.takeIf { it != 0 } ?: DEFAULT_SERVING_PORT
        if (port != DEFAULT_SERVING_PORT) {
            runtime["port"] = port
        }
        val gpus = (spec["gpuCount"] as? Number)?.toLong() ?: 0L
        if (gpus != 0L) {
            runtime["gpuCount"] = gpus
        }
        return if (runtime.isEmpty()) "" else canonical.writeValueAsString(runtime)
    }

    /**
     * A record is used only when it is whole: all four fields present as strings, and an image that is not empty.
     * The storage URI may be empty, because the CRD lets a deployment without an engine serve none, and a release from
     * such a deployment keeps that state as its rollback target.
     * Anything else was edited by hand and is treated as absent.
     * Absent costs a name in the answer or refuses a rollback; filling a gap with an empty string would roll back to a
     * spec nobody kept, such as one with no image.
     */
    private fun decode(value: String?): ModelRelease? {
        if (value.isNullOrBlank()) {
            return null
        }
        val m = try {
            json.readValue(value, Any::class.java) as? Map<*, *>
        } catch (e: Exception) {
            null
        } ?: return null
        return release(m)
    }

    private fun release(m: Map<*, *>): ModelRelease? {
        val id = m["id"] as? String
        val storageUri = m["storageUri"] as? String
        val image = m["image"] as? String
        val revision = m["modelRevision"] as? String
        if (id == null || storageUri == null || image.isNullOrEmpty() || revision == null) {
            return null
        }
        return ModelRelease(id, storageUri, image, revision)
    }
}

private fun writerFor(client: KubernetesClient): KubernetesClient {
    val config = ConfigBuilder(client.configuration).withRequestRetryBackoffLimit(0).build()
    val factory = HttpClientUtils.getHttpClientFactory()
    return KubernetesClientBuilder().withConfig(config).withHttpClientFactory(factory)
        .withHttpClientBuilderConsumer { it.addOrReplaceInterceptor(TokenRefreshInterceptor.NAME, NoResend(config, factory)) }
        .build()
}

/**
 * Fabric8's token interceptor with its resend after a failure turned off.
 * shouldFail is the hook the class gives for that choice: true makes afterFailure answer that the request is not to be
 * sent again, so the 401 reaches the caller as the answer to the one request that was sent.
 */
private class NoResend(config: Config, factory: HttpClient.Factory) :
    TokenRefreshInterceptor(config, factory, Instant.now()) {
    override fun shouldFail(response: HttpResponse<*>): Boolean = true
}

/**
 * A tenant's namespace by the gateway's rule (internal/gateway/ratelimit.go, policyForTenant): the oldest
 * GPUQuotaPolicy naming the tenant, ties broken by the lower name, and its targetNamespace.
 * Using the gateway's rule means a tenant can release only into the namespace its own requests are routed to.
 */
@Component
class KubernetesTenantNamespaces(private val client: KubernetesClient) : TenantNamespaces {

    override fun read(): TenantNamespaces.Policies =
        Policies(kube { client.genericKubernetesResources(GPU_QUOTA_POLICIES).list().items })

    // The phase lags the deletion timestamp, so either one is enough.
    override fun namespace(namespace: String): Optional<TenantNamespaces.Namespace> =
        Optional.ofNullable(kube { client.namespaces().withName(namespace).get() }).map {
            TenantNamespaces.Namespace(
                it.metadata?.labels?.get(TENANT_LABEL),
                it.metadata?.deletionTimestamp != null || it.status?.phase == "Terminating",
            )
        }
}

private class Policies(private val policies: List<GenericKubernetesResource>) : TenantNamespaces.Policies {

    override fun namespaceOf(tenant: String): Optional<String> {
        val oldest = policies
            .filter { (it.mapOrNull("spec")?.get("tenant") as? String) == tenant }
            // RFC 3339 times in UTC with a fixed format, as the apiserver writes them, sort as strings.
            .minWithOrNull(compareBy<GenericKubernetesResource>({ it.metadata.creationTimestamp ?: "" }, { it.metadata.name }))
        val ns = oldest?.mapOrNull("spec")?.get("targetNamespace") as? String
        // An empty namespace would match no request, but it is refused here too rather than relied on.
        return Optional.ofNullable(ns?.takeIf { it.isNotEmpty() })
    }

    override fun tenantsTargeting(namespace: String): Set<String> = policies
        .filter { (it.mapOrNull("spec")?.get("targetNamespace") as? String) == namespace }
        .mapNotNull { it.mapOrNull("spec")?.get("tenant") as? String }
        .toSet()
}

/**
 * Runs a Kubernetes call and turns an apiserver that cannot answer into a refusal a caller may retry.
 * Fabric8 reports a request that got no HTTP response, a refused connection for one, as code -1 (0 in older paths).
 * A 403 from the apiserver is left alone: it means this service's own RBAC is wrong, which is a fault, not an outage.
 * An interrupt at the call's deadline also arrives as code -1; ClusterCalls recognises it by its cause first.
 * A 429 that outlasted the client's own retries is throttling, which a caller should back off from and retry as well.
 */
internal fun <T> kube(block: () -> T): T = try {
    block()
} catch (e: KubernetesClientException) {
    if (e.code <= 0 || e.code == 429 || e.code >= 500) {
        throw ClusterUnavailableException("the Kubernetes API is unavailable", e)
    }
    throw e
}

@Suppress("UNCHECKED_CAST")
private fun GenericKubernetesResource.map(key: String): MutableMap<String, Any?> =
    additionalProperties[key] as? MutableMap<String, Any?> ?: error("InferenceDeployment has no $key")

@Suppress("UNCHECKED_CAST")
private fun MutableMap<String, Any?>.map(key: String): MutableMap<String, Any?> =
    this[key] as? MutableMap<String, Any?> ?: error("InferenceDeployment spec has no $key")

private fun GenericKubernetesResource.mapOrNull(key: String): Map<*, *>? = additionalProperties[key] as? Map<*, *>
