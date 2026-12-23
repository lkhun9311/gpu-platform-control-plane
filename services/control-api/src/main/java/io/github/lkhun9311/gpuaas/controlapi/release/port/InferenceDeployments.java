package io.github.lkhun9311.gpuaas.controlapi.release.port;

import io.github.lkhun9311.gpuaas.controlapi.release.DeploymentState;
import io.github.lkhun9311.gpuaas.controlapi.release.ModelRelease;
import io.github.lkhun9311.gpuaas.controlapi.release.ReleaseOperation;
import java.util.Optional;

/** Where InferenceDeployments are read and their release fields written. */
public interface InferenceDeployments {

    Optional<DeploymentState> find(String namespace, String name);

    /**
     * Writes current into the spec and records it, and records previous as the rollback target, in one write that
     * succeeds only if the object is still the version read.
     * Spec and record change together, so no reader ever sees a spec whose rollback target belongs to another release.
     *
     * @param previous null removes the kept rollback target
     * @param operation remembered on the object by the same write, so it is known exactly when the write happened; null
     *     for a write that names no operation
     * @param attempt the call that writes, remembered the same way, so a lost outcome can be read off the object
     * @param beforeUpdate runs after the object's last read, before that read's outcome is reported or the update is
     *     sent; a throw from it sends nothing and reports nothing else
     * @return the object as written, whose generation is the one the rollout will report on
     * @throws io.github.lkhun9311.gpuaas.controlapi.release.ReleaseStateException when the operation cannot be remembered
     *     on the object; nothing was sent then
     * @throws io.github.lkhun9311.gpuaas.controlapi.release.ConcurrentReleaseException when it changed since the read
     */
    DeploymentState write(DeploymentState read, ModelRelease current, ModelRelease previous,
            ReleaseOperation.Key operation, String attempt, Runnable beforeUpdate);
}
