package io.github.lkhun9311.gpuaas.controlapi.release;

import java.nio.charset.StandardCharsets;
import java.security.MessageDigest;
import java.security.NoSuchAlgorithmException;
import java.util.HexFormat;
import java.util.List;

/**
 * A finished write as the object remembers it: which call made it, for which request, and what it answered.
 *
 * @param key null when the caller named no operation; the write is remembered all the same, because the audit trail
 *     settles a lost outcome by finding the attempt here
 * @param attempt the server's ID of the call that wrote it; empty in a record made before attempts were recorded
 * @param after the mark of the object the write was decided on, which names the one write before it; empty when unknown
 * @param from the generation the write was decided on, and so the only one at which its retry is not stale
 * @param generation a generation at which the object was seen to hold this release, which is the one the write started
 *     from when admission turned it into no change; 0 when no such generation is known, and then the outcome is unknown
 * @param current the release as that generation holds it, or as it was sent when the generation is not known; null when only the ID was
 *     kept, for lack of room
 * @param previous null when the operation kept no rollback target
 */
public record ReleaseOperation(
        Key key, String attempt, String after, long from, long generation, ModelRelease current, ModelRelease previous) {

    /** The same write with its outcome unknown, which still refuses a retry and names its attempt, in little room. */
    public ReleaseOperation withoutResult() {
        return new ReleaseOperation(key, attempt, after, from, 0, null, null);
    }

    /**
     * @param id the caller's operation ID
     * @param request the hash of the request that used it, which tells a retry from another request under the same ID
     */
    public record Key(String id, String request) {

        /**
         * The caller's name is part of the request, so an ID two callers happen to share never gives one of them the
         * other's result.
         * Each part is hashed with its length in front, so no two different requests join into the same bytes.
         */
        static Key of(String kind, String caller, ReleaseIntent intent, ModelRelease requested) {
            MessageDigest sha;
            try {
                sha = MessageDigest.getInstance("SHA-256");
            } catch (NoSuchAlgorithmException e) {
                throw new IllegalStateException(e);
            }
            for (String part : List.of(kind, caller, intent.expectedUid(), Long.toString(intent.expectedGeneration()),
                    requested.id(), requested.storageUri(), requested.image(), requested.modelRevision())) {
                byte[] bytes = part.getBytes(StandardCharsets.UTF_8);
                sha.update((bytes.length + ":").getBytes(StandardCharsets.UTF_8));
                sha.update(bytes);
            }
            return new Key(intent.operationId(), HexFormat.of().formatHex(sha.digest()));
        }
    }
}
