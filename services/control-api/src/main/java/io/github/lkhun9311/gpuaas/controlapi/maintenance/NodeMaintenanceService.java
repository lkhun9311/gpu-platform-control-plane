package io.github.lkhun9311.gpuaas.controlapi.maintenance;

import io.github.lkhun9311.gpuaas.controlapi.error.InvalidRequestException;
import io.github.lkhun9311.gpuaas.controlapi.error.NotFoundException;
import io.github.lkhun9311.gpuaas.controlapi.maintenance.port.MaintenanceStore;
import io.github.lkhun9311.gpuaas.controlapi.maintenance.port.MaintenanceStore.Request;
import io.github.lkhun9311.gpuaas.controlapi.maintenance.port.MaintenanceStore.Step;
import io.github.lkhun9311.gpuaas.controlapi.maintenance.port.Nodes;
import io.github.lkhun9311.gpuaas.controlapi.maintenance.port.Nodes.Node;
import io.github.lkhun9311.gpuaas.controlapi.security.Caller;
import java.util.List;
import java.util.Map;
import java.util.Optional;
import java.util.UUID;
import java.util.function.Function;
import java.util.function.Predicate;
import java.util.stream.Collectors;
import org.springframework.stereotype.Service;

/** What a person asks of node maintenance; it stores the wish, and {@link MaintenanceReconciler} carries it out. */
@Service
public class NodeMaintenanceService {

    static final int NEWEST = 100;

    /** Transitions of the loop can pass a person's in between, and there are fewer phases than this. */
    private static final int TRIES = 10;

    public record NodeView(Node node, Maintenance maintenance) {}

    public record Detail(Maintenance maintenance, List<Step> steps) {}

    private final Nodes nodes;
    private final MaintenanceStore store;
    private final MaintenanceProperties props;

    public NodeMaintenanceService(Nodes nodes, MaintenanceStore store, MaintenanceProperties props) {
        this.nodes = nodes;
        this.store = store;
        this.props = props;
    }

    public List<NodeView> nodes() {
        requireOn();
        Map<String, Maintenance> open = store.open().stream().collect(Collectors.toMap(Maintenance::nodeName, Function.identity()));
        // Another node can have the name by now, and the maintenance is not about that one.
        return nodes.list().stream()
                .map(n -> new NodeView(n, open.get(n.name()) instanceof Maintenance m && m.nodeUid().equals(n.uid()) ? m : null)).toList();
    }

    public List<Maintenance> newest() {
        requireOn();
        return store.newest(NEWEST);
    }

    public Detail detail(UUID id) {
        requireOn();
        return new Detail(require(id), store.steps(id));
    }

    public Maintenance request(Caller actor, Request r) {
        requireOn();
        if (r.key() == null || r.key().isBlank() || r.key().length() > 200) {
            throw new InvalidRequestException("the header Idempotency-Key has to hold 1 to 200 characters");
        }
        // The key is looked at before the node, so a repeated request is answered also when the node is gone by now.
        Optional<Maintenance> before = store.byKey(r.key());
        if (before.isPresent()) {
            return same(before.get(), r);
        }
        Node node = nodes.find(r.node()).orElseThrow(() -> new NotFoundException("no node " + r.node()));
        long gpus = r.gpus() != null ? r.gpus() : node.gpuCapacity();
        if (gpus < 1) {
            throw new MaintenanceConflictException("node " + r.node() + " reports no GPU, so the request has to say how many to expect back");
        }
        Optional<Maintenance> added = store.add(actor, r, node.uid(), gpus);
        if (added.isPresent()) {
            return added.get();
        }
        Optional<Maintenance> raced = store.byKey(r.key());
        if (raced.isPresent()) {
            return same(raced.get(), r);
        }
        String open = store.open().stream().filter(m -> m.nodeName().equals(r.node())).findFirst()
                .map(m -> " " + m.id()).orElse("");
        throw new MaintenanceConflictException("node " + r.node() + " has the open maintenance" + open);
    }

    private static Maintenance same(Maintenance m, Request r) {
        boolean gpus = r.gpus() == null ? !m.gpusGiven() : m.gpusGiven() && m.expectedGpus() == r.gpus();
        if (!m.nodeName().equals(r.node()) || !m.reason().equals(r.reason()) || !gpus) {
            throw new MaintenanceConflictException("this Idempotency-Key was used for another request");
        }
        return m;
    }

    /** The work on the node is done; the node comes back after the checks. */
    public Maintenance complete(Caller actor, UUID id) {
        return ask(actor, id, "node_maintenance.complete", m -> Phase.VERIFYING, m -> switch (m.phase()) {
            case IN_MAINTENANCE -> true;
            case VERIFYING, RETURNING, RETURNED -> false;
            default -> throw new MaintenanceConflictException("maintenance " + id + " is " + m.phase() + ", so no work on the node can be done yet");
        });
    }

    public Maintenance cancel(Caller actor, UUID id) {
        // One that still waits never touched its node, so there is nothing to undo and it does not count as a node that is out.
        return ask(actor, id, "node_maintenance.cancel", m -> m.phase() == Phase.REQUESTED ? Phase.CANCELLED : Phase.CANCELLING, m -> {
            if (m.phase() == Phase.CANCELLING || m.phase() == Phase.CANCELLED) {
                return false;
            }
            if (!m.phase().cancellable()) {
                throw new MaintenanceConflictException("maintenance " + id + " is " + m.phase()
                        + "; only complete brings the node back from there, because it checks the node");
            }
            return true;
        });
    }

    /** @param moves whether the maintenance has to move, or false when it already did what is asked */
    private Maintenance ask(Caller actor, UUID id, String action, Function<Maintenance, Phase> to, Predicate<Maintenance> moves) {
        requireOn();
        for (int i = 0; i < TRIES; i++) {
            Maintenance m = require(id);
            if (!moves.test(m)) {
                return m;
            }
            if (store.moveFor(actor, action, m, to.apply(m))) {
                return require(id);
            }
        }
        throw new MaintenanceConflictException("maintenance " + id + " keeps changing; ask again");
    }

    private Maintenance require(UUID id) {
        return store.find(id).orElseThrow(() -> new NotFoundException("no maintenance " + id));
    }

    private void requireOn() {
        if (!props.enabled()) {
            throw new MaintenanceOffException();
        }
    }
}
