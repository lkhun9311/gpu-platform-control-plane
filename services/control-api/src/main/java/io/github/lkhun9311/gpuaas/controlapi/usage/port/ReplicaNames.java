package io.github.lkhun9311.gpuaas.controlapi.usage.port;

/** Whether a gateway replica exists, asked before anyone has configured it. */
public interface ReplicaNames {

    /** True when the host of url has an address, whether or not anything answers there. */
    boolean exists(String url);
}
