package io.github.lkhun9311.gpuaas.controlapi.release;

/**
 * One read of an InferenceDeployment: what its spec serves, what the release calls recorded on it, and its status.
 *
 * @param version the object's resourceVersion, which a write must still match
 * @param spec the release fields as the spec holds them, with no name
 * @param recorded the release the last release call wrote, or null; stale when the spec was edited since
 * @param previous the rollback target the last release call kept, or null
 * @param hasEngine whether spec.engine is set, which is where spec.engine.vllm.modelRevision lives
 * @param trackedBy the Argo CD marker found on the object, or null when Argo CD does not track it
 * @param fixedZero whether spec.replicas is the replica target and is zero, which no autoscaler or external owner
 *     overrides
 * @param modelName spec.model.name, the name the gateway routes by
 * @param recordedModelName the model name the last release call wrote beside its release, or null
 * @param runtime spec.engine without its model revision, and spec.admission, in one canonical form; empty when neither
 *     is set
 * @param recordedRuntime the runtime the last release call wrote beside its release; empty when it wrote none
 */
public record DeploymentState(
        String namespace,
        String name,
        String version,
        ModelRelease spec,
        ModelRelease recorded,
        ModelRelease previous,
        boolean hasEngine,
        String trackedBy,
        boolean fixedZero,
        String modelName,
        String recordedModelName,
        String runtime,
        String recordedRuntime,
        RolloutStatus status) {

    /**
     * The release the spec serves now.
     * The recorded name is kept only while the spec still serves what it named, under the model name it was released
     * for, so an edit made outside this API, a renamed route included, is reported, and kept as a rollback target,
     * under no name rather than under the name of what it replaced.
     */
    public ModelRelease serving() {
        return recordedStillServes() ? recorded : spec.named("");
    }

    /**
     * Whether the spec still serves the recorded release, under the model name the gateway routed it by and with the
     * engine configuration and admission mode it was released with.
     * An engine profile or an admission mode changed outside this API leaves every release field alone, and the kept
     * release restored under it would run with an engine command line it never ran with.
     */
    public boolean recordedStillServes() {
        return recorded != null && recorded.servesSameAs(spec) && modelName.equals(recordedModelName)
                && runtime.equals(recordedRuntime);
    }
}
