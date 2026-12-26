package io.github.lkhun9311.gpuaas.controlapi.release.port;

import io.github.lkhun9311.gpuaas.controlapi.release.TenantApiKey;
import java.util.List;

/** Asks the gateway, with a tenant's own key, what each replica behind one of the tenant's deployments serves. */
public interface ServedModels {

    /** False when no gateway is configured, so nothing can ever be asked. */
    boolean configured();

    /**
     * @throws NotAnsweredException when the gateway gave no answer that says what is served
     */
    Answer ask(TenantApiKey tenantApiKey, String deployment);

    /**
     * The deployment as the gateway knows it and what each replica that can still answer said.
     *
     * @param uncovered each way a request can reach something the list does not speak for, or empty when there is none
     * @param refusal why the gateway refuses chat requests to the deployment now, or empty when it does not
     */
    record Answer(
            String namespace, String name, String uid, long generation, String model, List<String> uncovered, String refusal,
            List<Replica> replicas) {
    }

    /**
     * @param draining whether its Pod is being deleted, so it can answer and does not count as one of the deployment's
     * @param answered whether the engine listed the deployment's model name
     * @param reason why it did not, or empty
     * @param artifact the address the engine says it loaded, or empty
     * @param revision the revision the engine says it loaded, or empty
     */
    record Replica(
            String pod, String podUid, boolean draining, boolean answered, String reason, String artifact, String revision) {
    }

    /** The message is shown to the caller, so it never carries the key or an address. */
    class NotAnsweredException extends RuntimeException {
        public NotAnsweredException(String message) {
            super(message);
        }
    }
}
