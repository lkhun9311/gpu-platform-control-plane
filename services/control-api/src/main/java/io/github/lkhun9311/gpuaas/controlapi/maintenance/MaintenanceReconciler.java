package io.github.lkhun9311.gpuaas.controlapi.maintenance;

import io.github.lkhun9311.gpuaas.controlapi.maintenance.port.MaintenanceStore;
import io.github.lkhun9311.gpuaas.controlapi.maintenance.port.Nodes;
import io.github.lkhun9311.gpuaas.controlapi.maintenance.port.Nodes.Node;
import io.github.lkhun9311.gpuaas.controlapi.maintenance.port.Nodes.Pod;
import io.github.lkhun9311.gpuaas.controlapi.release.ClusterUnavailableException;
import java.util.ArrayList;
import java.util.HashSet;
import java.util.List;
import java.util.Set;
import java.util.UUID;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;

/**
 * Brings each node to what its open maintenance asks for, one step per pass.
 *
 * <p>Every replica runs it and none holds a lock while it calls the cluster, because a lock does not stop a replica that
 * stalls and sends its call later.
 * What keeps two of them apart is in the calls: a node is written only as it was read, a Pod is evicted by uid, and a
 * maintenance moves only from the version that was read.
 */
public class MaintenanceReconciler {

    private static final Logger log = LoggerFactory.getLogger(MaintenanceReconciler.class);

    /** How many Pods a reason names; the rest are counted. */
    private static final int NAMED = 5;

    private final Nodes cluster;
    private final MaintenanceStore store;
    private final MaintenanceProperties props;

    public MaintenanceReconciler(Nodes cluster, MaintenanceStore store, MaintenanceProperties props) {
        this.cluster = cluster;
        this.store = store;
        this.props = props;
    }

    public void reconcile() {
        store.admit(props.maxNodesOut());
        for (Maintenance m : store.open()) {
            try {
                // Read for each one just before its step, because a long drain before it would make a shared reading old.
                step(m, cluster.find(m.nodeName()).orElse(null));
            } catch (ClusterUnavailableException e) {
                // Every other one would wait for the same apiserver.
                log.warn("node maintenances wait until the Kubernetes API answers: {}", e.getMessage());
                return;
            } catch (RuntimeException e) {
                // One that cannot go on must not keep the ones after it where they are.
                log.error("maintenance {} of node {} made no step; the next pass tries again", m.id(), m.nodeName(), e);
            }
        }
        try {
            sweep(cluster.list());
        } catch (ClusterUnavailableException e) {
            log.warn("taints of closed node maintenances stay until the Kubernetes API answers: {}", e.getMessage());
        }
    }

    private void step(Maintenance m, Node node) {
        if (node == null || !node.uid().equals(m.nodeUid())) {
            move(m, Phase.ABANDONED, node == null ? "the node is gone" : "the node was replaced by another of the same name");
            return;
        }
        switch (m.phase()) {
            case REQUESTED -> store.blocked(m, "as many nodes are out as the limit of " + props.maxNodesOut() + " allows");
            case BLOCKING -> {
                if (held(m, node)) {
                    move(m, Phase.DRAINING, "");
                }
            }
            case DRAINING -> {
                if (held(m, node) && drained(m)) {
                    move(m, Phase.IN_MAINTENANCE, "");
                }
            }
            case IN_MAINTENANCE -> {
                if (held(m, node) && drained(m)) {
                    store.blocked(m, "");
                }
            }
            case VERIFYING -> {
                // A node without the taint was open for work, so the time it was watched does not count.
                String failed = node.blockedFor(m.id()) ? failed(m, node)
                        : foreign(m, node) ? of(node) : "the node had lost the maintenance's taint";
                if (store.checked(m, failed.isEmpty(), failed, props.settle())) {
                    move(m, Phase.RETURNING, "");
                }
                if (!foreign(m, node)) {
                    cluster.block(node, m.id());
                }
            }
            case RETURNING -> {
                // The decision can be old by now, when no replica ran after it was stored.
                String failed = failed(m, node);
                // The taint can be gone already, and a node that is not healthy goes out again then too.
                if (!failed.isEmpty()) {
                    move(m, Phase.VERIFYING, failed);
                } else if (lifted(m, node)) {
                    move(m, Phase.RETURNED, "");
                }
            }
            case CANCELLING -> {
                if (lifted(m, node)) {
                    move(m, Phase.CANCELLED, "");
                }
            }
            default -> throw new IllegalStateException("a closed maintenance was read as open");
        }
    }

    /** Whether this maintenance's taint is on the node, after setting it where it was missing. */
    private boolean held(Maintenance m, Node node) {
        if (node.blockedFor(m.id())) {
            return true;
        }
        if (foreign(m, node)) {
            store.blocked(m, of(node));
            return false;
        }
        return cluster.block(node, m.id());
    }

    private static boolean foreign(Maintenance m, Node node) {
        return node.maintenance() != null && !node.marks(m.id());
    }

    private static String of(Node node) {
        return "the node carries the maintenance taint of " + node.maintenance();
    }

    private boolean lifted(Maintenance m, Node node) {
        return !node.marks(m.id()) || cluster.unblock(node, m.id());
    }

    /** Evicts what has to go, and answers whether nothing was left to evict. */
    private boolean drained(Maintenance m) {
        List<String> left = new ArrayList<>();
        List<Pod> pods = cluster.podsOn(m.nodeName());
        // The Pods are found by the node's name, so the node is read after them: were it another one by now, they could be its own.
        // Without the taint a Pod can have come since the list, so an empty list says nothing then.
        if (cluster.find(m.nodeName()).filter(n -> n.uid().equals(m.nodeUid()) && n.blockedFor(m.id())).isEmpty()) {
            return false;
        }
        for (Pod p : pods) {
            if (p.stays()) {
                continue;
            }
            if (p.leaving()) {
                left.add(p.path() + " is shutting down");
            } else if (!p.controlled()) {
                left.add(p.path() + " has no controller that would create it again");
            } else {
                // Somebody may have cancelled while the Pods before this one were evicted.
                if (store.find(m.id()).filter(now -> now.version() == m.version()).isEmpty()) {
                    return false;
                }
                left.add(p.path() + switch (cluster.evict(p)) {
                    case ACCEPTED -> " is shutting down";
                    case HELD -> " is held by a disruption budget";
                    case CHANGED -> " changed while it was evicted";
                    case REFUSED -> " could not be evicted";
                });
            }
        }
        if (left.isEmpty()) {
            return true;
        }
        String more = left.size() > NAMED ? " and " + (left.size() - NAMED) + " more" : "";
        store.blocked(m, String.join(", ", left.subList(0, Math.min(NAMED, left.size()))) + more);
        return false;
    }

    /** The first check of the return that the node fails, in words, or empty. */
    private static String failed(Maintenance m, Node node) {
        if (!node.ready()) {
            return "the node is not Ready";
        }
        if (node.gpuAllocatable() < m.expectedGpus()) {
            return "the node offers " + node.gpuAllocatable() + " of " + m.expectedGpus() + " GPUs";
        }
        return node.faultTaints().isEmpty() ? "" : "the node has the fault taint " + String.join(", ", node.faultTaints());
    }

    private void move(Maintenance m, Phase to, String note) {
        if (store.move(m, to, note)) {
            log.info("maintenance {} of node {}: {} to {} {}", m.id(), m.nodeName(), m.phase(), to, note);
        }
    }

    /**
     * Takes off a taint that a stalled replica set after its maintenance was closed.
     * A closed one never opens again, so it does not matter that the nodes were read before.
     */
    private void sweep(List<Node> nodes) {
        Set<UUID> ids = new HashSet<>();
        for (Node n : nodes) {
            UUID id = id(n.maintenance());
            if (id != null) {
                ids.add(id);
            }
        }
        if (ids.isEmpty()) {
            return;
        }
        Set<UUID> closed = store.closed(ids);
        for (Node n : nodes) {
            UUID id = id(n.maintenance());
            if (id == null || !closed.contains(id)) {
                continue;
            }
            try {
                if (cluster.unblock(n, id)) {
                    log.warn("took the taint of the closed maintenance {} off node {}", id, n.name());
                }
            } catch (RuntimeException e) {
                log.warn("the taint of the closed maintenance {} stays on node {} until the next pass: {}", id, n.name(), e.getMessage());
            }
        }
    }

    /** Null for a value that this service did not write. */
    private static UUID id(String value) {
        if (value == null) {
            return null;
        }
        try {
            UUID id = UUID.fromString(value);
            return id.toString().equals(value) ? id : null;
        } catch (IllegalArgumentException e) {
            return null;
        }
    }
}
