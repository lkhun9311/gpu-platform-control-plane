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
     * @param serving the serving container, found by its name; no name and no ID when the Pod has none
     * @param arguments every command word and argument of the serving container
     * @param initArguments the same of the init containers, which is where a model's downloader runs
     */
    record EnginePod(String uid, Image serving, List<String> arguments, List<String> initArguments) {
    }

    /** @param id what the kubelet reports it started, or empty before it has */
    record Image(String name, String id) {
    }

    class NotReadableException extends RuntimeException {
        public NotReadableException(String message) {
            super(message);
        }
    }
}
