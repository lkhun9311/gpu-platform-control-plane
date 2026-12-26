package io.github.lkhun9311.gpuaas.controlapi.release.port;

import java.util.List;
import java.util.Optional;

/** Reads what a serving Pod was started with. */
public interface EnginePods {

    /**
     * @throws NotReadableException when this API may not read Pods in the namespace
     */
    Optional<EnginePod> find(String namespace, String name);

    /**
     * The parts of a Pod that cannot change while its containers live, apart from the image, whose change restarts them.
     *
     * @param serving the serving container, found by its name; one with nothing set when the Pod has none or two
     * @param fetcher the init container that downloads the model, found by its name; one with nothing set likewise
     */
    record EnginePod(String uid, Container serving, Container fetcher) {
    }

    /** @param imageId what the kubelet reports it started, or empty before it has */
    record Container(String image, String imageId, List<String> command, List<String> arguments) {
        public static final Container NONE = new Container("", "", List.of(), List.of());
    }

    class NotReadableException extends RuntimeException {
        public NotReadableException(String message) {
            super(message);
        }
    }
}
