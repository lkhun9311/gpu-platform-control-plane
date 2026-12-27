package io.github.lkhun9311.gpuaas.controlapi.usage;

import io.github.lkhun9311.gpuaas.controlapi.usage.port.ReplicaNames;
import java.net.InetAddress;
import java.net.URI;
import java.net.UnknownHostException;
import org.springframework.stereotype.Component;

/**
 * Asks the cluster's DNS, where a headless Service gives every Pod of a StatefulSet a name for as long as it has an
 * address.
 */
@Component
class DnsReplicaNames implements ReplicaNames {

    @Override
    public boolean exists(String url) {
        try {
            InetAddress.getByName(URI.create(url).getHost());
            return true;
        } catch (UnknownHostException e) {
            return false;
        }
    }
}
