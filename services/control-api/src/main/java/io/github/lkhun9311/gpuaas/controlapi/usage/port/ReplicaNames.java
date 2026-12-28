package io.github.lkhun9311.gpuaas.controlapi.usage.port;

import java.util.Set;

/** Where gateway replicas are, asked before anyone has configured them. */
public interface ReplicaNames {

    /** Every address of the host of url, whether or not anything answers there; empty when it has none. */
    Set<String> addresses(String url);
}
