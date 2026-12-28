package io.github.lkhun9311.gpuaas.controlapi.usage;

import io.github.lkhun9311.gpuaas.controlapi.usage.port.ReplicaNames;
import java.net.InetAddress;
import java.net.URI;
import java.net.UnknownHostException;
import java.util.Arrays;
import java.util.Set;
import java.util.stream.Collectors;
import org.springframework.stereotype.Component;

/**
 * Asks the cluster's DNS, where a headless Service gives every Pod of a StatefulSet a name for as long as it has an
 * address.
 */
@Component
class DnsReplicaNames implements ReplicaNames {

    @Override
    public Set<String> addresses(String url) {
        try {
            return Arrays.stream(InetAddress.getAllByName(URI.create(url).getHost())).map(InetAddress::getHostAddress)
                    .collect(Collectors.toUnmodifiableSet());
        } catch (UnknownHostException e) {
            return Set.of();
        }
    }
}
