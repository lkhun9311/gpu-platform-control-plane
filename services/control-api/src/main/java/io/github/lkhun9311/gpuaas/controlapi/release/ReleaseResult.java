package io.github.lkhun9311.gpuaas.controlapi.release;

/**
 * A release or rollback as written.
 *
 * @param generation the object's generation after the write, the one whose rollout the caller follows
 * @param previous the rollback target now kept on the object, or null
 * @param operationId the operation the object remembers this result under; empty when the caller named none, or when the
 *     object had no room left to remember it
 * @param uid the object's UID, which tells this object from one created again under the same name
 */
public record ReleaseResult(
        String namespace, String name, long generation, ModelRelease current, ModelRelease previous, String uid,
        String operationId) {}
