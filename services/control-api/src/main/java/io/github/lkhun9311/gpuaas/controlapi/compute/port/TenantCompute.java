package io.github.lkhun9311.gpuaas.controlapi.compute.port;

import io.github.lkhun9311.gpuaas.controlapi.release.port.TenantNamespaces;
import java.time.OffsetDateTime;
import java.util.List;
import java.util.Optional;

/**
 * The cluster as a person waiting at a screen reads it: each read gives up early and is not repeated.
 *
 * <p>Every method, those of {@link #namespaces} included, throws
 * {@link io.github.lkhun9311.gpuaas.controlapi.release.ClusterUnavailableException} when the apiserver does not
 * answer and {@link io.github.lkhun9311.gpuaas.controlapi.compute.ComputeUnreadableException} when it refuses this
 * service.
 */
public interface TenantCompute {

    TenantNamespaces namespaces();

    Page<Job> jobs(String namespace);

    Page<Queue> queues(String namespace);

    /** The tenant's oldest policy, which is the one that names its namespace, or empty when it targets another one by now. */
    Optional<Quota> quota(String tenant, String namespace);

    /** @param truncated whether the namespace holds more than was read */
    record Page<T>(List<T> items, boolean truncated) {}

    /**
     * A training job as one read found it, without its image, its command and the nodes it ran on.
     *
     * @param phase the controller's own, or empty before it looked
     * @param syncProblem why the controller could not make the job run, or empty
     * @param readyRanks null for a job that is no group and for one whose Pods have not reported
     * @param secondsToStart from admission to running as a decimal text, or null when nobody watched it start
     */
    record Job(String name, String queue, String phase, String syncProblem, boolean deleting, int pods, int gpusPerPod,
            Integer readyRanks, int attempts, int maxRestarts, OffsetDateTime createdAt, OffsetDateTime admittedAt,
            OffsetDateTime runningAt, String secondsToStart, OffsetDateTime changedAt) {}

    /**
     * A queue as one read found it.
     *
     * @param active null before Kueue looked, and the counts are null with it
     * @param gpusUsed null when Kueue has counted no GPUs
     */
    record Queue(String name, Boolean active, Long gpusUsed, Integer waiting, Integer admitted) {}

    /**
     * @param phase the controller's own, or empty before it looked
     * @param gpusUsed by what counts them, or null when that has not counted yet
     * @param fromQueue whether the training queue counts them and not the namespace
     * @param requestsPerMinute null when the policy sets no rate, and burst with it
     * @param maxOutputTokens null when the policy sets no such cap, and maxOpenRequests likewise
     */
    record Quota(String phase, int gpuLimit, Long gpusUsed, boolean fromQueue, Integer requestsPerMinute, Integer burst,
            Integer maxOutputTokens, Integer maxOpenRequests) {}
}
