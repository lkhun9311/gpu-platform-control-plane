package io.github.lkhun9311.gpuaas.controlapi.release;

import io.github.lkhun9311.gpuaas.controlapi.config.Role;
import io.github.lkhun9311.gpuaas.controlapi.error.InvalidRequestException;
import io.github.lkhun9311.gpuaas.controlapi.error.NotFoundException;
import io.github.lkhun9311.gpuaas.controlapi.release.port.InferenceDeployments;
import io.github.lkhun9311.gpuaas.controlapi.release.port.ModelReleaseUseCase;
import io.github.lkhun9311.gpuaas.controlapi.release.port.TenantNamespaces;
import io.github.lkhun9311.gpuaas.controlapi.security.Access;
import io.github.lkhun9311.gpuaas.controlapi.security.Caller;
import org.springframework.stereotype.Service;

/**
 * Releases and rollbacks as spec writes on an InferenceDeployment.
 *
 * <p>The controller already turns a spec change into a rollout and reports it in the object's status, so this class
 * only decides what to write and whether the caller may write it.
 * The rollback target lives on the object it belongs to, so a reader of the object sees the same history this API acts
 * on and there is no second store to fall out of step with it.
 */
@Service
public class ModelReleaseService implements ModelReleaseUseCase {

    private final InferenceDeployments deployments;
    private final TenantNamespaces namespaces;

    public ModelReleaseService(InferenceDeployments deployments, TenantNamespaces namespaces) {
        this.deployments = deployments;
        this.namespaces = namespaces;
    }

    @Override
    public ReleaseResult create(Caller caller, String namespace, String name, ModelRelease requested) {
        requireRef(namespace, name);
        authorize(caller, namespace, true);
        if (requested.storageUri().isBlank()) {
            throw new InvalidRequestException("release.storage_uri is required");
        }
        DeploymentState state = find(namespace, name);
        if (!requested.modelRevision().isEmpty() && !state.hasEngine()) {
            throw new InvalidRequestException("release.model_revision needs spec.engine, which this deployment does not set");
        }
        RolloutStatus s = state.status();
        // A release on top of an unfinished one would keep the unfinished one as the rollback target, so rolling back
        // could return to a release that never served.
        if (s.stateFor(s.generation()) != RolloutState.READY) {
            throw new ReleaseStateException("the deployment is not Ready at generation " + s.generation()
                    + " (phase " + s.phase() + ", observed " + s.observedGeneration()
                    + "); wait for its rollout or roll it back");
        }
        ModelRelease target = new ModelRelease(
                requested.id(),
                requested.storageUri(),
                requested.image().isEmpty() ? state.spec().image() : requested.image(),
                requested.modelRevision().isEmpty() ? state.spec().modelRevision() : requested.modelRevision());
        if (target.servesSameAs(state.spec())) {
            throw new ReleaseUnchangedException("the deployment already serves this release");
        }
        DeploymentState written = deployments.write(state, target, state.serving());
        return result(written);
    }

    @Override
    public ReleaseResult rollback(Caller caller, String namespace, String name) {
        requireRef(namespace, name);
        authorize(caller, namespace, true);
        DeploymentState state = find(namespace, name);
        ModelRelease previous = state.previous();
        if (previous == null) {
            throw new ReleaseStateException("no release is kept to roll back to");
        }
        if (!previous.modelRevision().isEmpty() && !state.hasEngine()) {
            throw new ReleaseStateException("the kept release names a model revision, and spec.engine has since been removed");
        }
        if (previous.servesSameAs(state.spec())) {
            throw new ReleaseUnchangedException("the deployment already serves the kept release");
        }
        // The rollback is allowed in any rollout state, because a release that never becomes Ready is what it is for.
        // The rolled-back release is not kept, so a second rollback cannot bounce between the two.
        DeploymentState written = deployments.write(state, previous, null);
        return result(written);
    }

    @Override
    public RolloutStatus status(Caller caller, String namespace, String name) {
        requireRef(namespace, name);
        authorize(caller, namespace, false);
        return find(namespace, name).status();
    }

    /**
     * An admin acts in any namespace; a tenant-bound caller only in the namespace its tenant's GPUQuotaPolicy targets.
     * The role rule is Access's, applied to the caller's own tenant once the namespace is known to be that tenant's.
     * It runs before the object is read, so a refusal is the same whether or not the deployment exists.
     */
    private void authorize(Caller caller, String namespace, boolean write) {
        if (caller == null) {
            throw new ReleaseDeniedException();
        }
        if (caller.role() == Role.ADMIN) {
            return;
        }
        String tenant = caller.tenant();
        // A usage-reader is bound to no tenant, so it has no namespace and is refused here.
        if (tenant == null) {
            throw new ReleaseDeniedException();
        }
        if (!namespaces.namespaceOf(tenant).map(namespace::equals).orElse(false)) {
            throw new ReleaseDeniedException();
        }
        boolean allowed = write ? Access.mayManageReleases(caller, tenant) : Access.mayRead(caller, tenant);
        if (!allowed) {
            throw new ReleaseDeniedException();
        }
    }

    private DeploymentState find(String namespace, String name) {
        return deployments.find(namespace, name).orElseThrow(
                () -> new NotFoundException("InferenceDeployment " + namespace + "/" + name + " not found"));
    }

    private static void requireRef(String namespace, String name) {
        if (namespace == null || namespace.isBlank() || name == null || name.isBlank()) {
            throw new InvalidRequestException("deployment.namespace and deployment.name are required");
        }
    }

    private static ReleaseResult result(DeploymentState w) {
        return new ReleaseResult(w.namespace(), w.name(), w.status().generation(), w.serving(), w.previous());
    }
}
