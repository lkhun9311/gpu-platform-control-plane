package io.github.lkhun9311.gpuaas.controlapi.release;

/**
 * A release or rollback as written.
 *
 * @param generation the object's generation after the write, the one whose rollout the caller follows
 * @param previous the rollback target now kept on the object, or null
 */
public record ReleaseResult(String namespace, String name, long generation, ModelRelease current, ModelRelease previous) {}
