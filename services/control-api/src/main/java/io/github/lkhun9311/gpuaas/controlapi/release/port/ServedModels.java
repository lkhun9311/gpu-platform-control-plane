package io.github.lkhun9311.gpuaas.controlapi.release.port;

import java.util.List;

/** Asks the gateway, with a tenant's own key, what each replica behind one of the tenant's deployments serves. */
public interface ServedModels {

    /** False when no gateway is configured, so nothing can ever be asked. */
    boolean configured();

    /**
     * @throws NotAnsweredException when the gateway gave no answer that says what is served
     */
    Answer ask(String tenantApiKey, String deployment);

    /**
     * The deployment as the gateway knows it and what each ready replica said.
     *
     * @param complete false when a ready replica may be missing from the list
     */
    record Answer(
            String namespace, String name, String uid, long generation, String model, boolean complete, List<Replica> replicas) {
    }

    /**
     * @param answered whether the engine listed the deployment's model name
     * @param reason why it did not, or empty
     * @param artifact the address the engine says it loaded, or empty
     * @param revision the revision the engine says it loaded, or empty
     */
    record Replica(String pod, String podUid, boolean answered, String reason, String artifact, String revision) {
    }

    /** The message is shown to the caller, so it never carries the key or an address. */
    class NotAnsweredException extends RuntimeException {
        public NotAnsweredException(String message) {
            super(message);
        }
    }
}
