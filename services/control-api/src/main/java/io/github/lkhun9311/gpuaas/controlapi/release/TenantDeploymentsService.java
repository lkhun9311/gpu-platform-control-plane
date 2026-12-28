package io.github.lkhun9311.gpuaas.controlapi.release;

import io.github.lkhun9311.gpuaas.controlapi.release.port.TenantDeployments;
import io.github.lkhun9311.gpuaas.controlapi.release.port.TenantDeploymentsQuery;
import io.github.lkhun9311.gpuaas.controlapi.release.port.TenantNamespaces;
import io.github.lkhun9311.gpuaas.controlapi.tenant.TenantService;
import java.util.Comparator;
import java.util.Optional;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;
import org.springframework.stereotype.Service;

/**
 * Finds a tenant's namespace, reads its deployments and says of each what the tenant may know.
 *
 * <p>The namespace rule is {@link ModelReleaseService}'s for a read: the one the tenant's oldest policy targets, and only
 * while it carries that tenant's own label.
 */
@Service
public class TenantDeploymentsService implements TenantDeploymentsQuery {

    private static final Logger log = LoggerFactory.getLogger(TenantDeploymentsService.class);

    private final TenantDeployments cluster;
    private final TenantService tenants;

    public TenantDeploymentsService(TenantDeployments cluster, TenantService tenants) {
        this.cluster = cluster;
        this.tenants = tenants;
    }

    @Override
    public TenantDeploymentList ofTenant(String tenant) {
        tenants.require(tenant);
        String namespace = own(tenant).name();
        var found = cluster.in(namespace);
        // The namespace may have passed to another tenant while it was read, and then what was found is not this one's.
        Own after = own(tenant);
        if (!after.name().equals(namespace)) {
            log.warn("the namespace of tenant {} changed while its deployments were read", tenant);
            throw new NoTenantNamespaceException();
        }
        return new TenantDeploymentList(found.stream()
                .sorted(Comparator.comparing(ObservedDeployment::name))
                .map(d -> shown(d, after.terminating()))
                .toList());
    }

    private record Own(String name, boolean terminating) {}

    /** Every refusal is the same to the caller, because the difference would say that another tenant holds the namespace. */
    private Own own(String tenant) {
        Optional<String> name = cluster.namespaces().read().namespaceOf(tenant);
        if (name.isEmpty()) {
            log.warn("tenant {} has no GPUQuotaPolicy that names a namespace", tenant);
            throw new NoTenantNamespaceException();
        }
        Optional<TenantNamespaces.Namespace> ns = cluster.namespaces().namespace(name.get());
        if (ns.isEmpty() || !tenant.equals(ns.get().tenant())) {
            log.warn("the policy of tenant {} targets namespace {}, which {}", tenant, name.get(),
                    ns.isEmpty() ? "does not exist" : "does not carry its label");
            throw new NoTenantNamespaceException();
        }
        return new Own(name.get(), ns.get().terminating());
    }

    private static TenantDeployment shown(ObservedDeployment d, boolean terminating) {
        Verdict v = d.deleting() || terminating ? Verdict.BEING_REMOVED : verdict(d);
        return new TenantDeployment(d.name(), d.model(), v.state, d.readyReplicas(), d.desiredReplicas(), d.changedAt(),
                v == Verdict.READY ? null : new Reason(v.code, v.message + stillAnswering(v, d), v.action));
    }

    /** Said only where the state alone would read as an outage. */
    private static String stillAnswering(Verdict v, ObservedDeployment d) {
        if (d.readyReplicas() == 0 || v == Verdict.BEING_REMOVED || v == Verdict.SCALED_TO_ZERO) {
            return "";
        }
        return d.readyReplicas() == 1 ? " One replica can answer meanwhile."
                : " " + d.readyReplicas() + " replicas can answer meanwhile.";
    }

    /** The controller's words, turned into what the tenant can use; the controller's message is never looked at. */
    static Verdict verdict(ObservedDeployment d) {
        AvailableCondition a = d.available();
        // A status written for an earlier spec says nothing about this one.
        if (a == null || d.observedGeneration() < d.generation() || a.observedGeneration() < d.generation()) {
            return d.readyReplicas() == 0 ? Verdict.NOT_STARTED_YET : Verdict.CHANGE_NOT_PICKED_UP;
        }
        return switch (a.reason()) {
            case "MinimumReplicasAvailable" -> "True".equals(a.status()) ? Verdict.READY : Verdict.UNKNOWN;
            case "ScaledToZero" -> Verdict.SCALED_TO_ZERO;
            case "RolloutInProgress" -> d.readyReplicas() == 0 ? Verdict.STARTING : Verdict.ROLLING_OUT;
            case "CapacityBlocked" -> switch (d.capacityReason()) {
                case "QuotaExceeded", "AwaitingQuotaAdmission" -> Verdict.QUOTA_USED_UP;
                default -> Verdict.NO_FREE_GPU;
            };
            case "ProgressDeadlineExceeded" -> Verdict.DID_NOT_START;
            case "ModelFetchFailed", "ModelFetchRefused" -> Verdict.MODEL_NOT_DOWNLOADED;
            case "DeploymentConflict", "ServiceConflict", "InferenceServiceConflict", "PredictorNameConflict",
                    "QuotaPolicyMissing", "QuotaPolicyAmbiguous", "ModelFetchUnavailable", "ModelReaderMissing",
                    "ModelReaderExposed", "KServeBackendDisabled", "EngineTLSUnavailable", "EngineTLSUnsupported",
                    "EngineCertificateConflict" -> Verdict.PLATFORM_SETUP;
            // KServe's own failure follows this prefix, and it is about the model server's start.
            default -> a.reason().startsWith("KServe") ? Verdict.DID_NOT_START : Verdict.UNKNOWN;
        };
    }

    enum Verdict {
        READY(State.READY, null, null, null),
        NOT_STARTED_YET(State.STARTING, Code.CHANGE_NOT_PICKED_UP, "The platform has not started it yet.",
                "Wait a minute. If it stays like this, tell a platform administrator the deployment's name."),
        CHANGE_NOT_PICKED_UP(State.UPDATING, Code.CHANGE_NOT_PICKED_UP, "It was changed, and the platform has not acted on the change yet.",
                "Wait a minute. If it stays like this, tell a platform administrator the deployment's name."),
        STARTING(State.STARTING, Code.STARTING, "The model server is starting, and no replica is ready yet.",
                "Wait. Loading a large model takes several minutes."),
        ROLLING_OUT(State.UPDATING, Code.ROLLING_OUT, "A change is being rolled out.",
                "Nothing to do. It is ready when every replica runs the change."),
        NO_FREE_GPU(State.WAITING, Code.NO_FREE_GPU, "The platform has no free GPU for it now.",
                "Wait. It starts by itself when there is room. If it is urgent, ask a platform administrator for capacity."),
        QUOTA_USED_UP(State.WAITING, Code.QUOTA_USED_UP, "It is waiting for GPU quota.",
                "Stop something else that your tenant runs, or ask a platform administrator for more quota."),
        DID_NOT_START(State.FAILED, Code.DID_NOT_START, "The model server did not become ready in the time it is given.",
                "Roll back to the last release that worked, or release a corrected version. A tenant administrator can do both."),
        MODEL_NOT_DOWNLOADED(State.FAILED, Code.MODEL_NOT_DOWNLOADED, "The model could not be downloaded.",
                "Check the model's address and version in the release. If both are right, tell a platform administrator."),
        SCALED_TO_ZERO(State.STOPPED, Code.SCALED_TO_ZERO, "It is scaled to zero, so nothing answers its requests.",
                "Ask whoever manages your deployments to scale it up."),
        BEING_REMOVED(State.REMOVING, Code.BEING_REMOVED, "It is being removed.",
                "Send requests to another deployment."),
        PLATFORM_SETUP(State.FAILED, Code.PLATFORM_SETUP, "The platform is not set up to run it.",
                "You cannot fix this yourself. Tell a platform administrator the deployment's name."),
        UNKNOWN(State.UNKNOWN, Code.UNKNOWN, "It is not ready, and the platform gave no reason that can be explained here.",
                "Tell a platform administrator the deployment's name.");

        private final State state;
        private final Code code;
        private final String message;
        private final String action;

        Verdict(State state, Code code, String message, String action) {
            this.state = state;
            this.code = code;
            this.message = message;
            this.action = action;
        }
    }
}
