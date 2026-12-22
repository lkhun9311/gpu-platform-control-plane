package io.github.lkhun9311.gpuaas.controlapi.release.port;

import io.github.lkhun9311.gpuaas.controlapi.release.ModelRelease;
import io.github.lkhun9311.gpuaas.controlapi.release.ReleaseIntent;
import io.github.lkhun9311.gpuaas.controlapi.release.ReleaseResult;
import io.github.lkhun9311.gpuaas.controlapi.release.RolloutStatus;
import io.github.lkhun9311.gpuaas.controlapi.security.Caller;

/**
 * Releases a model on an InferenceDeployment and rolls it back by writing its spec, so the controller's own rollout
 * does the replacing.
 * Every method decides the caller's right to the namespace before it reads the object.
 *
 * <p>A write whose intent names a release the object is no longer at is a ConcurrentReleaseException, with nothing
 * written.
 * A write whose operation ID the object remembers returns the first result, with nothing written, and is an
 * InvalidRequestException when the request differs from the first one.
 */
public interface ModelReleaseUseCase {

    /**
     * @param requested an empty image or model revision keeps the deployment's own
     * @throws io.github.lkhun9311.gpuaas.controlapi.release.ReleaseDeniedException for a namespace the caller may not
     *     write
     * @throws io.github.lkhun9311.gpuaas.controlapi.release.ReleaseStateException while the deployment is not Ready at
     *     its current generation
     * @throws io.github.lkhun9311.gpuaas.controlapi.release.ReleaseUnchangedException when the spec already serves it
     */
    ReleaseResult create(Caller caller, String namespace, String name, ModelRelease requested, ReleaseIntent intent);

    /**
     * @throws io.github.lkhun9311.gpuaas.controlapi.release.ReleaseStateException when no release is kept to return to
     */
    ReleaseResult rollback(Caller caller, String namespace, String name, ReleaseIntent intent);

    /** The status as the controller last wrote it; a viewer of the tenant may read it. */
    RolloutStatus status(Caller caller, String namespace, String name);
}
