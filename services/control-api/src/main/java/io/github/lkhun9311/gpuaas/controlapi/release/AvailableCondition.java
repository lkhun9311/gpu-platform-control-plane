package io.github.lkhun9311.gpuaas.controlapi.release;

/** The controller's Available condition as it stands on the object, copied and not interpreted. */
public record AvailableCondition(String status, String reason, String message, long observedGeneration) {}
