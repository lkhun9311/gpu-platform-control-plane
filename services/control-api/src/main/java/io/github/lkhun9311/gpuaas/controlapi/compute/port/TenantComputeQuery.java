package io.github.lkhun9311.gpuaas.controlapi.compute.port;

import java.time.OffsetDateTime;
import java.util.List;

/**
 * A tenant's training jobs, queues and quota in what its own people may see of them.
 *
 * <p>Every method throws what
 * {@link io.github.lkhun9311.gpuaas.controlapi.release.port.TenantDeploymentsQuery#ofTenant} throws, so an outage is
 * never an empty list.
 */
public interface TenantComputeQuery {

    enum JobState { WAITING, STARTING, RUNNING, SUCCEEDED, FAILED, REMOVING, UNKNOWN }

    enum JobCode { NOT_PICKED_UP, WAITING_FOR_QUOTA, STARTING, JOB_FAILED, NAME_TAKEN, NOT_ACCEPTED, RESTARTS_USED_UP, BEING_REMOVED, UNKNOWN }

    /**
     * Why a job does not run, as far as the tenant can use it.
     *
     * @param message what is the matter, in this API's own words and never the cluster's
     * @param action what the tenant can do about it
     */
    record JobReason(JobCode code, String message, String action) {}

    /**
     * @param gpus of all its Pods together
     * @param readyRanks how many Pods of a group are ready; null when it is no group or that is not known
     * @param attempts how often a group that may restart was started; 0 for any other job
     * @param admittedAt null when nobody watched its admission, and runningAt when nobody saw it run
     * @param secondsToStart from admission to running, as a decimal text; null when it was not watched
     * @param reason null when it runs or has succeeded
     */
    record TrainingJob(String name, String queue, JobState state, int pods, int gpusPerPod, long gpus, Integer readyRanks,
            int attempts, int maxRestarts, OffsetDateTime createdAt, OffsetDateTime admittedAt, OffsetDateTime runningAt,
            String secondsToStart, OffsetDateTime changedAt, JobReason reason) {}

    /** @param truncated whether the tenant has more jobs than are listed */
    record TrainingJobList(boolean truncated, List<TrainingJob> items) {}

    enum QueueState { OPEN, CLOSED, UNKNOWN }

    /**
     * @param gpusUsed null when it is not known, and waiting and admitted likewise
     * @param message what a state other than OPEN means, and null for OPEN
     */
    record TenantQueue(String name, QueueState state, Long gpusUsed, Integer waiting, Integer admitted, String message) {}

    record TenantQueueList(boolean truncated, List<TenantQueue> items) {}

    enum QuotaState { ACTIVE, PENDING, PROBLEM }

    /** What counts the GPUs in use: the training queue, or everything that asks for a GPU in the tenant's namespace. */
    enum UsedFrom { TRAINING_QUEUE, NAMESPACE }

    /**
     * @param gpusUsed null when nothing has counted them yet, which is not the same as none
     * @param requestsPerMinute null when no rate is set, and burst with it
     * @param maxOutputTokens what one request may ask for, or null when no such cap is set
     * @param maxOpenRequests how many requests may be at an engine at once, or null when no such cap is set
     * @param message what a state other than ACTIVE means, and null for ACTIVE
     */
    record TenantQuota(QuotaState state, int gpuLimit, Long gpusUsed, UsedFrom usedFrom, Integer requestsPerMinute,
            Integer burst, Integer maxOutputTokens, Integer maxOpenRequests, String message) {}

    /** The newest first. */
    TrainingJobList trainingJobs(String tenant);

    /** In the order of their names. */
    TenantQueueList queues(String tenant);

    TenantQuota quota(String tenant);
}
