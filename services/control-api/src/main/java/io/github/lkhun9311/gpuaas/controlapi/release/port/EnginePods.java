package io.github.lkhun9311.gpuaas.controlapi.release.port;

import java.util.List;
import java.util.Map;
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

    /**
     * @param imageId what the kubelet reports it started, or empty before it has
     * @param files the files the Pod's own annotations give it, by the path each is mounted at
     * @param mounts every path something is mounted at, those of the files included
     */
    record Container(String image, String imageId, List<String> command, List<String> arguments,
            Map<String, GivenFile> files, List<String> mounts) {
        public static final Container NONE = new Container("", "", List.of(), List.of());

        public Container(String image, String imageId, List<String> command, List<String> arguments) {
            this(image, imageId, command, arguments, Map.of(), List.of());
        }
    }

    /**
     * A file whose content is one annotation of the Pod.
     * An annotation can be edited while the containers live, and a file mounted by itself keeps what it held when its
     * container was made, so the content is evidence only while the annotation is as the Pod was created with.
     *
     * @param doubt why the content may not be what the container was given, or empty when it is
     */
    record GivenFile(String content, String doubt) {
    }

    class NotReadableException extends RuntimeException {
        public NotReadableException(String message) {
            super(message);
        }
    }
}
