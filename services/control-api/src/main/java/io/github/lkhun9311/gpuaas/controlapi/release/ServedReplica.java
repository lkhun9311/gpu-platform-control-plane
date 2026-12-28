package io.github.lkhun9311.gpuaas.controlapi.release;

/**
 * One serving replica compared with a release.
 *
 * @param matches true only when everything the engine and its Pod say agrees with the release
 * @param reason why matches is false, or empty
 * @param storageUri the address the engine says it loaded, or empty when it does not say
 * @param modelRevision the revision the engine says it loaded, else the one its command line or its model.json pins, else empty
 * @param image the image its Pod runs, or empty when the Pod was not read
 * @param imageId the image ID the kubelet reports, recorded and not compared
 * @param differs true only when it was found to serve something else, and false also when nobody could judge it
 */
public record ServedReplica(
        String pod,
        String podUid,
        boolean matches,
        String reason,
        String storageUri,
        String modelRevision,
        String image,
        String imageId,
        boolean differs) {
}
