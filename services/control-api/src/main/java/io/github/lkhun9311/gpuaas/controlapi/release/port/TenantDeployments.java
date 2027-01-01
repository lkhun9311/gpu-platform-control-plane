package io.github.lkhun9311.gpuaas.controlapi.release.port;

import io.github.lkhun9311.gpuaas.controlapi.release.ObservedDeployment;
import java.util.List;

/**
 * The cluster as a person waiting at a screen reads it: each read gives up early and is not repeated.
 *
 * <p>Every method, those of {@link #namespaces} included, throws
 * {@link io.github.lkhun9311.gpuaas.controlapi.release.ClusterUnavailableException} when the apiserver does not
 * answer and {@link io.github.lkhun9311.gpuaas.controlapi.release.DeploymentsUnreadableException} when it
 * refuses this service.
 */
public interface TenantDeployments {

    TenantNamespaces namespaces();

    List<ObservedDeployment> in(String namespace);
}
