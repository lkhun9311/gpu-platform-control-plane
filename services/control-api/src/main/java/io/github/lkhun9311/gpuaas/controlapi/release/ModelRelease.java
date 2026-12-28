package io.github.lkhun9311.gpuaas.controlapi.release;

import java.util.Objects;

/**
 * The spec fields that decide which model a deployment serves, and the name its releaser gave them.
 *
 * @param id the caller's name for the release; empty when no release call wrote it
 * @param modelRevision empty when the deployment has no spec.engine, whose vllm and triton blocks are the only places the field exists
 */
public record ModelRelease(String id, String storageUri, String image, String modelRevision) {

    public ModelRelease {
        id = Objects.requireNonNullElse(id, "");
        storageUri = Objects.requireNonNullElse(storageUri, "");
        image = Objects.requireNonNullElse(image, "");
        modelRevision = Objects.requireNonNullElse(modelRevision, "");
    }

    /** Whether both name the same served model, whatever either is called; the name changes no rollout. */
    public boolean servesSameAs(ModelRelease o) {
        return storageUri.equals(o.storageUri) && image.equals(o.image) && modelRevision.equals(o.modelRevision);
    }

    public ModelRelease named(String newId) {
        return new ModelRelease(newId, storageUri, image, modelRevision);
    }
}
