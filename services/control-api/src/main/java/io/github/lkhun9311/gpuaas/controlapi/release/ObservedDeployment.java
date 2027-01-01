package io.github.lkhun9311.gpuaas.controlapi.release;

import java.time.OffsetDateTime;

/**
 * One InferenceDeployment as a list of its namespace found it, with what its state is judged by.
 *
 * @param desiredReplicas null when an autoscaler or an external owner sets the target
 * @param available the Available condition, or null before the controller has written one
 * @param capacityReason the reason of the CapacityBlocked condition while that is True, or empty
 * @param changedAt when Available last changed, by the cluster's clock, or null
 */
public record ObservedDeployment(
        String name,
        String model,
        long generation,
        long observedGeneration,
        int readyReplicas,
        Integer desiredReplicas,
        boolean deleting,
        AvailableCondition available,
        String capacityReason,
        OffsetDateTime changedAt) {}
