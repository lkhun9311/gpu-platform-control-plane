package io.github.lkhun9311.gpuaas.controlapi.maintenance.port;

import java.util.List;
import java.util.Optional;
import java.util.UUID;

/**
 * The cluster's nodes and the Pods on them.
 *
 * <p>A call throws {@code release.ClusterUnavailableException} when the apiserver gave no answer.
 */
public interface Nodes {

    /** The taint of a maintenance, whose value is the maintenance's id. */
    String TAINT = "platform.lkhun9311.github.io/maintenance";

    List<Node> list();

    Optional<Node> find(String name);

    /**
     * Sets the taint of this maintenance, or changes nothing when it is there and keeps work away.
     *
     * @param seen the node as it was read; a node that changed since is left alone
     * @return false when the node changed since it was read, so the caller has to read it again
     */
    boolean block(Node seen, UUID maintenance);

    /** Removes the taint of this maintenance and no other, under the same condition as {@link #block}. */
    boolean unblock(Node seen, UUID maintenance);

    List<Pod> podsOn(String node);

    Eviction evict(Pod pod);

    /**
     * @param version what a write of this node is conditional on
     * @param gpuCapacity the GPUs the node says it has
     * @param gpuAllocatable the GPUs it offers now
     * @param maintenance the value of the maintenance taint, or null without one
     * @param held whether that taint keeps work away, which it does with the effect NoSchedule
     * @param faultTaints the keys of the operator's fault taints on it
     */
    record Node(
            String name,
            String uid,
            String version,
            boolean ready,
            boolean cordoned,
            long gpuCapacity,
            long gpuAllocatable,
            String maintenance,
            boolean held,
            List<String> faultTaints) {

        public boolean blockedFor(UUID id) {
            return held && marks(id);
        }

        /** Whether the taint is of this maintenance, whatever its effect. */
        public boolean marks(UUID id) {
            return id.toString().equals(maintenance);
        }
    }

    /**
     * @param stays whether a drain leaves it: a DaemonSet's Pod, a mirror Pod or a finished one
     * @param controlled whether something would create it again elsewhere
     * @param leaving whether it is already being deleted
     */
    record Pod(String namespace, String name, String uid, boolean stays, boolean controlled, boolean leaving) {
        public String path() {
            return namespace + "/" + name;
        }
    }

    enum Eviction {
        /** The Pod is on its way out or gone. */
        ACCEPTED,
        /** A disruption budget allows no eviction now. */
        HELD,
        /** The Pod changed or was replaced since it was read, so the next pass decides on what is there then. */
        CHANGED,
        /** The apiserver refused it for a reason of its own. */
        REFUSED
    }
}
