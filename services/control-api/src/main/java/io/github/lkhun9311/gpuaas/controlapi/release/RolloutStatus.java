package io.github.lkhun9311.gpuaas.controlapi.release;

/**
 * The status block of an InferenceDeployment, as the controller wrote it.
 *
 * @param available null until the controller has set the condition
 */
public record RolloutStatus(
        long generation, long observedGeneration, String phase, int readyReplicas, AvailableCondition available) {

    public RolloutState stateFor(long target) {
        return RolloutState.of(target, observedGeneration, phase);
    }
}
