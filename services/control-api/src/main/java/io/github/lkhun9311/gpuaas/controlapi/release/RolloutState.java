package io.github.lkhun9311.gpuaas.controlapi.release;

/**
 * Where the rollout of one generation stands, read from the controller's own status and nothing else.
 * It is the console's reading (web/console/src/screens/Deployments.tsx, rolloutState), so the API and the screen cannot
 * disagree about one object.
 */
public enum RolloutState {
    NOT_OBSERVED,
    PENDING,
    PROGRESSING,
    READY,
    FAILED;

    /**
     * The state for a target generation.
     * A status observed at an older generation describes the spec before it, so its phase says nothing about the target.
     */
    public static RolloutState of(long target, long observedGeneration, String phase) {
        if (observedGeneration < target) {
            return NOT_OBSERVED;
        }
        return switch (phase == null ? "" : phase) {
            case "Ready" -> READY;
            case "Degraded" -> FAILED;
            case "Pending" -> PENDING;
            case "Progressing" -> PROGRESSING;
            // A phase this enum has not learned is not evidence of a finished rollout, so it never ends a stream.
            default -> NOT_OBSERVED;
        };
    }

    public boolean terminal() {
        return this == READY || this == FAILED;
    }
}
