package io.github.lkhun9311.gpuaas.controlapi.maintenance;

/** How far a maintenance got; what each one does is in docs/superpowers/specs/2027-01-02-node-maintenance-design.md. */
public enum Phase {
    REQUESTED,
    BLOCKING,
    DRAINING,
    IN_MAINTENANCE,
    VERIFYING,
    RETURNING,
    RETURNED,
    CANCELLING,
    CANCELLED,
    ABANDONED;

    public boolean closed() {
        return this == RETURNED || this == CANCELLED || this == ABANDONED;
    }

    /** From IN_MAINTENANCE on somebody may have opened the machine, so the way back goes through the checks. */
    public boolean cancellable() {
        return this == REQUESTED || this == BLOCKING || this == DRAINING;
    }
}
