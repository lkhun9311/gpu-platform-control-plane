package io.github.lkhun9311.gpuaas.controlapi.release;

import java.util.List;

/**
 * What one check of the served revision found.
 *
 * @param verdict whether every serving replica serves the release
 * @param reason why it is not MATCHES, or empty
 * @param mayChange false when no later check of the same stream can end differently
 * @param replicas every replica that was asked
 */
public record ServedCheck(Verdict verdict, String reason, boolean mayChange, List<ServedReplica> replicas) {

    /** UNVERIFIED is its own answer, so a check that could not run is never read as one that passed or failed. */
    public enum Verdict { MATCHES, MISMATCH, UNVERIFIED }

    /** A check that could not run now and may run later. */
    public static ServedCheck unverified(String reason) {
        return new ServedCheck(Verdict.UNVERIFIED, reason, true, List.of());
    }

    /** A check that no retry within the same stream can make run. */
    public static ServedCheck impossible(String reason) {
        return new ServedCheck(Verdict.UNVERIFIED, reason, false, List.of());
    }
}
