package io.github.lkhun9311.gpuaas.controlapi.release.port;

import java.time.OffsetDateTime;
import java.util.List;

/** A tenant's deployments in what its own people may see of them. */
public interface TenantDeploymentsQuery {

    enum State { READY, STARTING, UPDATING, WAITING, FAILED, STOPPED, REMOVING, UNKNOWN }

    /** Why a deployment is not ready, as far as the tenant can use it. */
    enum Code {
        CHANGE_NOT_PICKED_UP, STARTING, ROLLING_OUT, NO_FREE_GPU, QUOTA_USED_UP, DID_NOT_START, MODEL_NOT_DOWNLOADED,
        SCALED_TO_ZERO, BEING_REMOVED, PLATFORM_SETUP, UNKNOWN
    }

    /**
     * @param message what is the matter, in this API's own words and never the cluster's
     * @param action what the tenant can do about it
     */
    record Reason(Code code, String message, String action) {}

    /**
     * @param model the name a request asks for, or empty when no request can reach it
     * @param desiredReplicas null when an autoscaler sets the target
     * @param changedAt when its readiness last changed, by the cluster's clock; null when that is not known
     * @param reason null when it is ready
     */
    record TenantDeployment(String name, String model, State state, int readyReplicas, Integer desiredReplicas,
            OffsetDateTime changedAt, Reason reason) {}

    record TenantDeploymentList(List<TenantDeployment> items) {}

    /**
     * In the order of their names.
     *
     * @throws io.github.lkhun9311.gpuaas.controlapi.tenant.TenantNotFoundException when there is no such tenant
     * @throws io.github.lkhun9311.gpuaas.controlapi.release.NoTenantNamespaceException when the tenant has no
     *     namespace of its own
     * @throws io.github.lkhun9311.gpuaas.controlapi.release.ClusterUnavailableException when the cluster does
     *     not answer, which is never an empty list
     */
    TenantDeploymentList ofTenant(String tenant);
}
