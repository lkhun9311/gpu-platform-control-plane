package io.github.lkhun9311.gpuaas.controlapi.release;

import io.github.lkhun9311.gpuaas.controlapi.security.Caller;
import java.util.UUID;

/**
 * One release or rollback call, from its request to what became of it.
 *
 * <p>It is filled in while the call runs, because a call that ends in a refusal has no result to carry what was
 * learnt before it, and the audit trail records refusals as well.
 * One call has one attempt, and a retry of the same operation is another attempt.
 */
public final class ReleaseAttempt {

    public enum Kind { CREATE, ROLLBACK }

    /** What the call did to the object. */
    public enum Effect {
        /** Nothing was sent, or the apiserver refused it. */
        NOT_APPLIED,
        /** The update may have been sent and its answer is not known; only the object can tell. */
        UNSETTLED,
        APPLIED,
        /** The operation was already done, and its first result was returned. */
        REPLAYED,
        /** The object no longer holds the evidence, so nothing can tell. */
        UNDECIDABLE
    }

    private final String id = UUID.randomUUID().toString();
    private final Kind kind;
    private final Caller caller;
    private final String namespace;
    private final String name;
    private final ModelRelease requested;
    private final ReleaseIntent intent;

    private String tenant;
    private String uid;
    private ModelRelease from;
    private long fromGeneration;
    private String recordMark;
    private ModelRelease to;
    private long toGeneration;
    private Effect effect = Effect.NOT_APPLIED;

    private ReleaseAttempt(
            Kind kind, Caller caller, String namespace, String name, ModelRelease requested, ReleaseIntent intent) {
        this.kind = kind;
        this.caller = caller;
        this.namespace = namespace;
        this.name = name;
        this.requested = requested;
        this.intent = intent;
        this.tenant = caller == null ? null : caller.tenant();
        this.to = requested;
    }

    /** @param requested an empty image or model revision keeps the deployment's own */
    public static ReleaseAttempt create(
            Caller caller, String namespace, String name, ModelRelease requested, ReleaseIntent intent) {
        return new ReleaseAttempt(Kind.CREATE, caller, namespace, name, requested, intent);
    }

    public static ReleaseAttempt rollback(Caller caller, String namespace, String name, ReleaseIntent intent) {
        return new ReleaseAttempt(Kind.ROLLBACK, caller, namespace, name, null, intent);
    }

    /** An admin is bound to no tenant, so its call is recorded under the tenant whose namespace it acts in. */
    void inNamespaceOf(String owner) {
        if (tenant == null) {
            tenant = owner;
        }
    }

    void read(DeploymentState state) {
        uid = state.status().uid();
        from = state.serving();
        fromGeneration = state.status().generation();
        recordMark = state.recordMark();
    }

    void decided(ModelRelease target) {
        to = target;
    }

    void sending() {
        effect = Effect.UNSETTLED;
    }

    void refused() {
        effect = Effect.NOT_APPLIED;
    }

    /** The release as the apiserver returned it, because admission may have changed what was sent. */
    void applied(DeploymentState written) {
        toGeneration = written.status().generation();
        // At the generation it started from it changed nothing, and what stands kept the name it had.
        to = toGeneration == fromGeneration ? written.serving() : written.spec().named(to.id());
        effect = Effect.APPLIED;
    }

    void replayed(ReleaseResult first) {
        to = first.current();
        toGeneration = first.generation();
        effect = Effect.REPLAYED;
    }

    /** Made by the server, so no caller can name the attempt another call is looked up by. */
    public String id() {
        return id;
    }

    public Kind kind() {
        return kind;
    }

    public Caller caller() {
        return caller;
    }

    public String namespace() {
        return namespace;
    }

    public String name() {
        return name;
    }

    /** Null for a rollback, whose target is on the object. */
    public ModelRelease requested() {
        return requested;
    }

    public ReleaseIntent intent() {
        return intent;
    }

    /** The caller's tenant, or for an admin the namespace's; null until that is known. */
    public String tenant() {
        return tenant;
    }

    /** Null until the object was read. */
    public String uid() {
        return uid;
    }

    /** What the spec served when the object was read, or null before that. */
    public ModelRelease from() {
        return from;
    }

    public long fromGeneration() {
        return fromGeneration;
    }

    /** The mark of the object that was read, or null before that; see {@link DeploymentState#recordMark()}. */
    public String recordMark() {
        return recordMark;
    }

    /** What was asked for, then what was decided, then what was written; null for a rollback that ended before its target was known. */
    public ModelRelease to() {
        return to;
    }

    /** The generation of the release named by to(), or 0 when nothing was written. */
    public long toGeneration() {
        return toGeneration;
    }

    public Effect effect() {
        return effect;
    }
}
