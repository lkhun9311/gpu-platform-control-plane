package io.github.lkhun9311.gpuaas.controlapi.maintenance.port;

import io.github.lkhun9311.gpuaas.controlapi.maintenance.Maintenance;
import io.github.lkhun9311.gpuaas.controlapi.maintenance.Phase;
import io.github.lkhun9311.gpuaas.controlapi.security.Caller;
import java.time.Duration;
import java.time.OffsetDateTime;
import java.util.List;
import java.util.Optional;
import java.util.Set;
import java.util.UUID;

/** Where maintenances are kept. */
public interface MaintenanceStore {

    /** @param gpus null leaves the number to the node */
    record Request(String key, String node, String reason, Long gpus) {}

    record Step(OffsetDateTime at, Phase phase, String note) {}

    Optional<Maintenance> byKey(String key);

    Optional<Maintenance> find(UUID id);

    List<Step> steps(UUID id);

    List<Maintenance> newest(int limit);

    /** Every open one, oldest first. */
    List<Maintenance> open();

    /**
     * Stores a request and its audit entry.
     *
     * @return empty when the key is taken or the node has an open maintenance, which the caller then reads
     */
    Optional<Maintenance> add(Caller actor, Request request, String nodeUid, long gpus);

    /** Moves the oldest waiting requests on while fewer than {@code limit} nodes are out; calls that overlap are put in order. */
    void admit(int limit);

    /**
     * Moves a maintenance on and records the step.
     *
     * @return false when it is no longer at the version that was read
     */
    boolean move(Maintenance from, Phase to, String note);

    /** As {@link #move}, for a transition that a person asked for, with its audit entry. */
    boolean moveFor(Caller actor, String action, Maintenance from, Phase to);

    /** Stores what keeps it in its phase; the same words again change nothing. */
    void blocked(Maintenance m, String by);

    /**
     * Stores whether every check of the return holds now, and starts the time again when one does not.
     * A failure or a gap after a time that held makes a new version, so nobody moves the maintenance on by what it read before.
     *
     * @return whether they have all held for {@code settle}, by the database's clock
     */
    boolean checked(Maintenance m, boolean hold, String failed, Duration settle);

    /** Which of these ids belong to a closed maintenance. */
    Set<UUID> closed(Set<UUID> ids);
}
