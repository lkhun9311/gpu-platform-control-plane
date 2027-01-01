package io.github.lkhun9311.gpuaas.controlapi.release;

import java.util.List;
import java.util.Optional;

/**
 * One read of an InferenceDeployment: what its spec serves, what the release calls recorded on it, and its status.
 *
 * @param version the object's resourceVersion, which a write must still match
 * @param spec the release fields as the spec holds them, with no name
 * @param recorded the release the last release call wrote, or null; stale when the spec was edited since
 * @param previous the rollback target the last release call kept, or null
 * @param engine which engine spec.engine names, in whose block modelRevision lives
 * @param manifestSha256 spec.model.manifestSHA256, which pins the files of the address in the spec, or empty
 * @param trackedBy the Argo CD marker found on the object, or null when Argo CD does not track it
 * @param releaseOwner who the object's owner label hands its releases to, or null when it carries none
 * @param fixedZero whether spec.replicas is the replica target and is zero, which no autoscaler or external owner
 *     overrides
 * @param modelName spec.model.name, the name the gateway routes by
 * @param recordedModelName the model name the last release call wrote beside its release, or null
 * @param runtime spec.engine without vLLM's model revision, spec.admission, the serving port unless it is 8080, and the
 *     GPU count unless it is 0, in one canonical form; empty when none is set
 * @param recordedRuntime the runtime the last release call wrote beside its release; empty when it wrote none
 * @param recordedGeneration the generation the last release call's own write gave the object, or 0 when it recorded none
 * @param standingName the name of the release that serves, when the last release call changed no spec and so left it
 *     serving; empty when it did change it, or when the object no longer proves the name
 * @param recordMark changes with every release call the object accepted, whatever became of its spec; "none" before the
 *     first, and empty when the object cannot tell
 * @param lastAttempt the attempt whose write the object accepted last, or empty when its record does not say
 * @param operations the last writes this API made to this object, oldest first
 * @param deleting whether the object's deletion has begun, which a finalizer can hold off while it stays readable
 */
public record DeploymentState(
        String namespace,
        String name,
        String version,
        ModelRelease spec,
        ModelRelease recorded,
        ModelRelease previous,
        Engine engine,
        String manifestSha256,
        String trackedBy,
        String releaseOwner,
        boolean fixedZero,
        String modelName,
        String recordedModelName,
        String runtime,
        String recordedRuntime,
        long recordedGeneration,
        String standingName,
        String recordMark,
        String lastAttempt,
        List<ReleaseOperation> operations,
        boolean deleting,
        RolloutStatus status) {

    /** OTHER is a spec.engine this service does not know, whose revision it neither reads nor writes. */
    public enum Engine { NONE, VLLM, TRITON, OTHER }

    public boolean hasEngine() {
        return engine != Engine.NONE;
    }

    /**
     * The release the spec serves now.
     * The recorded name is kept only while the spec still serves what it named, under the model name it was released
     * for, so an edit made outside this API, a renamed route included, is reported, and kept as a rollback target,
     * under no name rather than under the name of what it replaced.
     * A release call that admission turned into no change left the generation where it was, and with it the release that
     * was serving, whose name the call kept.
     * The model itself is always taken from the spec, never from an annotation somebody may have changed.
     */
    public ModelRelease serving() {
        return recordedStillServes() ? recorded : spec.named(standingName);
    }

    /** Whether the platform downloads the model and holds its files to a manifest. */
    public boolean digestPinned() {
        return !manifestSha256.isEmpty();
    }

    Optional<ReleaseOperation> operation(String id) {
        return operations.stream().filter(o -> o.key() != null && o.key().id().equals(id)).findFirst();
    }

    /**
     * Whether the spec still serves the recorded release, under the model name the gateway routed it by and with the
     * engine configuration, admission settings, serving port and GPU count it was released with.
     * Any of those changed outside this API leaves every release field alone, and the kept release restored under it
     * would run in a way it never ran.
     * The generation must also be the one the release call's own write produced.
     * A spec edited outside this API and then put back matches the record by content, yet what ran in between, not the
     * kept release, preceded it; only the generation, which every spec write raises, shows that it happened.
     */
    public boolean recordedStillServes() {
        return recorded != null && recorded.servesSameAs(spec) && modelName.equals(recordedModelName)
                && runtime.equals(recordedRuntime) && recordedGeneration == status.generation();
    }
}
