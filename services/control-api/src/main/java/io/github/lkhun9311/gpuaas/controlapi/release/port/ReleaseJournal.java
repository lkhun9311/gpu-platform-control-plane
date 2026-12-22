package io.github.lkhun9311.gpuaas.controlapi.release.port;

import io.github.lkhun9311.gpuaas.controlapi.release.ModelRelease;
import io.github.lkhun9311.gpuaas.controlapi.release.ReleaseAttempt;
import java.time.Duration;
import java.util.List;

/** The durable record of release calls: what is about to be written, and what became of it. */
public interface ReleaseJournal {

    /**
     * Records that the attempt is about to write, and returns only once that record would survive a crash.
     * A throw means the write must not be sent.
     */
    void intend(ReleaseAttempt attempt);

    /**
     * Records how the call ended.
     * An attempt whose effect is known gets its one completed record; one that is unsettled keeps its intent open, with
     * the code beside it for whoever settles it.
     *
     * @param code the status code the caller was answered with
     */
    void complete(ReleaseAttempt attempt, String code);

    /**
     * Intents without a completed record, oldest first.
     *
     * @param olderThan by the journal's own clock, so the clocks of two replicas are never compared
     * @param afterId the last id already looked at, or 0
     */
    List<OpenIntent> open(Duration olderThan, long afterId, int limit);

    /**
     * Completes an open intent.
     * It does nothing when the attempt was completed meanwhile, by its own call or by another replica.
     *
     * @param observed the release as the object was seen to hold it, or null when it was not seen
     * @param generation the generation it was seen at, or 0; it says what that generation holds, and not who made it
     * @param evidence what the decision rests on, in words
     */
    void settle(OpenIntent intent, ReleaseAttempt.Effect effect, ModelRelease observed, long generation,
            String evidence);

    /**
     * @param uid the object the write was decided on
     * @param fromGeneration the generation it was decided at, so the write made fromGeneration + 1 or changed no spec
     * @param recordMark the mark of the object it was decided on, or empty when it had none
     */
    record OpenIntent(long id, String attempt, String namespace, String name, String uid, long fromGeneration,
            String recordMark) {}
}
