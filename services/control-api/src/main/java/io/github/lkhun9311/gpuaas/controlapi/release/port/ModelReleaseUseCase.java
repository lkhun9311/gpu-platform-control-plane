package io.github.lkhun9311.gpuaas.controlapi.release.port;

import io.github.lkhun9311.gpuaas.controlapi.release.ReleaseAttempt;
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
 *
 * <p>The attempt holds the request, and is filled with what the call found and did, a refused call's included.
 * Its intent is in the journal before anything is written; completing its record is the caller's part, because only
 * the caller knows how the call was answered.
 */
public interface ModelReleaseUseCase {

    /**
     * @throws io.github.lkhun9311.gpuaas.controlapi.release.ReleaseDeniedException for a namespace the caller may not
     *     write
     * @throws io.github.lkhun9311.gpuaas.controlapi.release.ReleaseStateException while the deployment is not Ready at
     *     its current generation
     * @throws io.github.lkhun9311.gpuaas.controlapi.release.ReleaseUnchangedException when the spec already serves it
     */
    ReleaseResult create(ReleaseAttempt attempt);

    /**
     * @throws io.github.lkhun9311.gpuaas.controlapi.release.ReleaseStateException when no release is kept to return to
     */
    ReleaseResult rollback(ReleaseAttempt attempt);

    /** The status as the controller last wrote it; a viewer of the tenant may read it. */
    RolloutStatus status(Caller caller, String namespace, String name);
}
