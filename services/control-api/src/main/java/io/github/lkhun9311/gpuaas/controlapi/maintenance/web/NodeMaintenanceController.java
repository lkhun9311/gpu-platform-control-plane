package io.github.lkhun9311.gpuaas.controlapi.maintenance.web;

import io.github.lkhun9311.gpuaas.controlapi.maintenance.Maintenance;
import io.github.lkhun9311.gpuaas.controlapi.maintenance.NodeMaintenanceService;
import io.github.lkhun9311.gpuaas.controlapi.maintenance.NodeMaintenanceService.Detail;
import io.github.lkhun9311.gpuaas.controlapi.maintenance.NodeMaintenanceService.NodeView;
import io.github.lkhun9311.gpuaas.controlapi.maintenance.Phase;
import io.github.lkhun9311.gpuaas.controlapi.maintenance.port.MaintenanceStore.Request;
import io.github.lkhun9311.gpuaas.controlapi.security.Caller;
import jakarta.validation.Valid;
import jakarta.validation.constraints.Min;
import jakarta.validation.constraints.NotBlank;
import jakarta.validation.constraints.Size;
import java.time.OffsetDateTime;
import java.util.List;
import java.util.UUID;
import org.springframework.http.HttpStatus;
import org.springframework.security.access.prepost.PreAuthorize;
import org.springframework.security.core.annotation.AuthenticationPrincipal;
import org.springframework.web.bind.annotation.GetMapping;
import org.springframework.web.bind.annotation.PathVariable;
import org.springframework.web.bind.annotation.PostMapping;
import org.springframework.web.bind.annotation.RequestBody;
import org.springframework.web.bind.annotation.RequestHeader;
import org.springframework.web.bind.annotation.RequestMapping;
import org.springframework.web.bind.annotation.ResponseStatus;
import org.springframework.web.bind.annotation.RestController;

/**
 * The REST adapter of node maintenance.
 * A node runs every tenant's Pods and the reasons name them, so all of it is the platform administrator's.
 */
@RestController
@RequestMapping("/api/v1")
public class NodeMaintenanceController {

    /** @param expectedGpus how many GPUs the node has to offer before it comes back; absent takes what it reports now */
    public record MaintenanceRequest(
            @NotBlank @Size(max = 253) String node, @NotBlank @Size(max = 500) String reason, @Min(1) Long expectedGpus) {}

    public record NodeAnswer(
            String name,
            boolean ready,
            boolean cordoned,
            long gpuCapacity,
            long gpuAllocatable,
            List<String> faultTaints,
            String maintenanceTaint,
            MaintenanceAnswer maintenance) {}

    /** @param blockedBy what keeps it in its phase, or empty */
    public record MaintenanceAnswer(
            UUID id,
            String node,
            Phase phase,
            OffsetDateTime phaseAt,
            String blockedBy,
            String reason,
            long expectedGpus,
            String requestedBy,
            OffsetDateTime requestedAt) {}

    public record StepAnswer(Phase phase, OffsetDateTime at, String note) {}

    public record MaintenanceDetail(MaintenanceAnswer maintenance, List<StepAnswer> steps) {}

    private final NodeMaintenanceService service;

    public NodeMaintenanceController(NodeMaintenanceService service) {
        this.service = service;
    }

    @GetMapping("/nodes")
    @PreAuthorize("@access.isAdmin(authentication)")
    public List<NodeAnswer> nodes() {
        return service.nodes().stream().map(NodeMaintenanceController::node).toList();
    }

    @GetMapping("/node-maintenances")
    @PreAuthorize("@access.isAdmin(authentication)")
    public List<MaintenanceAnswer> list() {
        return service.newest().stream().map(NodeMaintenanceController::answer).toList();
    }

    /** It answers before anything happened to the node; the phase says how far it got. */
    @PostMapping("/node-maintenances")
    @ResponseStatus(HttpStatus.ACCEPTED)
    @PreAuthorize("@access.isAdmin(authentication)")
    public MaintenanceAnswer request(@AuthenticationPrincipal Caller caller,
            @RequestHeader("Idempotency-Key") String key, @Valid @RequestBody MaintenanceRequest body) {
        return answer(service.request(caller, new Request(key, body.node(), body.reason(), body.expectedGpus())));
    }

    @GetMapping("/node-maintenances/{id}")
    @PreAuthorize("@access.isAdmin(authentication)")
    public MaintenanceDetail get(@PathVariable UUID id) {
        Detail d = service.detail(id);
        return new MaintenanceDetail(answer(d.maintenance()),
                d.steps().stream().map(s -> new StepAnswer(s.phase(), s.at(), s.note())).toList());
    }

    @PostMapping("/node-maintenances/{id}/complete")
    @ResponseStatus(HttpStatus.ACCEPTED)
    @PreAuthorize("@access.isAdmin(authentication)")
    public MaintenanceAnswer complete(@AuthenticationPrincipal Caller caller, @PathVariable UUID id) {
        return answer(service.complete(caller, id));
    }

    @PostMapping("/node-maintenances/{id}/cancel")
    @ResponseStatus(HttpStatus.ACCEPTED)
    @PreAuthorize("@access.isAdmin(authentication)")
    public MaintenanceAnswer cancel(@AuthenticationPrincipal Caller caller, @PathVariable UUID id) {
        return answer(service.cancel(caller, id));
    }

    private static NodeAnswer node(NodeView v) {
        var n = v.node();
        return new NodeAnswer(n.name(), n.ready(), n.cordoned(), n.gpuCapacity(), n.gpuAllocatable(), n.faultTaints(),
                n.maintenance(), v.maintenance() == null ? null : answer(v.maintenance()));
    }

    private static MaintenanceAnswer answer(Maintenance m) {
        return new MaintenanceAnswer(m.id(), m.nodeName(), m.phase(), m.phaseAt(), m.blockedBy(), m.reason(),
                m.expectedGpus(), m.requestedBy(), m.requestedAt());
    }
}
