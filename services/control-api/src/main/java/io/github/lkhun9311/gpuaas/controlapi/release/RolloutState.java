package io.github.lkhun9311.gpuaas.controlapi.release;

/**
 * Where the rollout of one generation stands.
 * {@link #of} reads it from the controller's own status and nothing else, as the console does
 * (web/console/src/screens/Deployments.tsx, rolloutState).
 * A stream then reports READY only after {@link ServedCheck}, so where the console still says Ready it can say
 * SERVED_MISMATCH or UNVERIFIED.
 */
public enum RolloutState {
    NOT_OBSERVED,
    PENDING,
    PROGRESSING,
    READY,
    FAILED,
    /** The controller says Ready, and a replica that answers requests serves something else. */
    SERVED_MISMATCH,
    /** The controller says Ready, and what is served could not be established. */
    UNVERIFIED;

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

    /** What the controller's READY becomes once the replicas were asked, or could not be. */
    public static RolloutState of(ServedCheck.Verdict verdict) {
        return switch (verdict) {
            case MATCHES -> READY;
            case MISMATCH -> SERVED_MISMATCH;
            case UNVERIFIED -> UNVERIFIED;
        };
    }

    public boolean terminal() {
        return this == READY || this == FAILED;
    }
}
