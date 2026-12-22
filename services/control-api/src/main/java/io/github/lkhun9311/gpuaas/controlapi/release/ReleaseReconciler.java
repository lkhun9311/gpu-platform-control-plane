package io.github.lkhun9311.gpuaas.controlapi.release;

import io.github.lkhun9311.gpuaas.controlapi.release.ReleaseAttempt.Effect;
import io.github.lkhun9311.gpuaas.controlapi.release.port.InferenceDeployments;
import io.github.lkhun9311.gpuaas.controlapi.release.port.ReleaseJournal;
import io.github.lkhun9311.gpuaas.controlapi.release.port.ReleaseJournal.OpenIntent;
import java.time.Duration;
import java.util.List;
import java.util.Optional;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;

/**
 * Completes the record of a release whose process died, or lost its answer, between the intent and the outcome.
 *
 * <p>It reads the object and writes only the journal.
 * Every replica runs it, because the journal takes one completed record per attempt whoever writes it.
 */
public class ReleaseReconciler {

    private static final Logger log = LoggerFactory.getLogger(ReleaseReconciler.class);

    private static final int PAGE = 100;

    private record Finding(Effect effect, ModelRelease observed, long generation, String evidence) {}

    private final InferenceDeployments deployments;
    private final ReleaseJournal journal;
    private final Duration settleAfter;

    /**
     * @param settleAfter how old an intent must be before "not on the object" can mean "never"; it has to cover the
     *     longest call and the longest the apiserver works on a request
     */
    public ReleaseReconciler(InferenceDeployments deployments, ReleaseJournal journal, Duration settleAfter) {
        this.deployments = deployments;
        this.journal = journal;
        this.settleAfter = settleAfter;
    }

    /** One pass over every open intent; it is not {@code @Scheduled}, because a slow pass would hold up the other tasks. */
    public void reconcile() {
        long after = 0;
        List<OpenIntent> page;
        do {
            page = journal.open(settleAfter, after, PAGE);
            for (OpenIntent intent : page) {
                after = intent.id();
                try {
                    settle(intent);
                } catch (ClusterUnavailableException e) {
                    // Every other intent would wait for the same apiserver, and none can be decided without it.
                    log.warn("release intents stay open until the Kubernetes API answers: {}", e.getMessage());
                    return;
                } catch (RuntimeException e) {
                    // One intent that cannot be settled must not keep the ones after it open.
                    log.error("release attempt {} was not settled; the next pass tries again", intent.attempt(), e);
                }
            }
        } while (page.size() == PAGE);
    }

    private void settle(OpenIntent intent) {
        Finding f = find(intent, deployments.find(intent.namespace(), intent.name()));
        journal.settle(intent, f.effect(), f.observed(), f.generation(), f.evidence());
        log.info("release attempt {} on {}/{} settled as {}: {}",
                intent.attempt(), intent.namespace(), intent.name(), f.effect(), f.evidence());
    }

    /**
     * Decides from the object alone what became of a write.
     * The write was conditional on the version read at fromGeneration, so it made generation fromGeneration + 1 or
     * changed no spec, and it left its attempt on the object in the same update.
     */
    private static Finding find(OpenIntent intent, Optional<DeploymentState> found) {
        if (found.isEmpty()) {
            return new Finding(Effect.UNDECIDABLE, null, 0, "the object is gone, and the evidence was on it");
        }
        DeploymentState now = found.get();
        if (!now.status().uid().equals(intent.uid())) {
            return new Finding(Effect.UNDECIDABLE, null, 0,
                    "the object was deleted and created again, and the evidence was on the first one");
        }
        long wouldBe = intent.fromGeneration() + 1;
        for (ReleaseOperation o : now.operations()) {
            if (o.attempt().equals(intent.attempt())) {
                return o.generation() == 0
                        ? new Finding(Effect.APPLIED, null, 0,
                                "the object carries this attempt, and was changed since in a way that hides its generation")
                        : new Finding(Effect.APPLIED, o.current(), o.generation(), "the object carries this attempt");
            }
        }
        if (now.status().generation() == intent.fromGeneration()) {
            return new Finding(Effect.NOT_APPLIED, null, 0,
                    "the object is still at generation " + intent.fromGeneration() + ", so nothing changed its spec");
        }
        for (ReleaseOperation o : now.operations()) {
            // Decided on the same generation and seen to have made the next one, so that one was not this write's.
            // The generation alone would not do: a write decided on the next one can have left the object there.
            if (o.from() == intent.fromGeneration() && o.generation() == wouldBe) {
                return new Finding(Effect.NOT_APPLIED, null, 0,
                        "generation " + wouldBe + " was written by attempt " + o.attempt());
            }
        }
        // Either an edit outside this API made that generation, or this write did and its evidence was removed or
        // pushed out since; the object reads the same in both cases.
        return new Finding(Effect.UNDECIDABLE, null, 0, "the object moved from generation " + intent.fromGeneration() + " to "
                + now.status().generation() + " and nothing on it says who wrote generation " + wouldBe);
    }
}
