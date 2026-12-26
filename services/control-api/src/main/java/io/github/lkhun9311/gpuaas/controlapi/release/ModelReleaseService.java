package io.github.lkhun9311.gpuaas.controlapi.release;

import io.github.lkhun9311.gpuaas.controlapi.error.InvalidRequestException;
import io.github.lkhun9311.gpuaas.controlapi.error.NotFoundException;
import io.github.lkhun9311.gpuaas.controlapi.release.port.InferenceDeployments;
import io.github.lkhun9311.gpuaas.controlapi.release.port.ModelReleaseUseCase;
import io.github.lkhun9311.gpuaas.controlapi.release.port.ReleaseJournal;
import io.github.lkhun9311.gpuaas.controlapi.release.port.TenantNamespaces;
import io.github.lkhun9311.gpuaas.controlapi.security.Access;
import io.github.lkhun9311.gpuaas.controlapi.security.Caller;
import java.util.Objects;
import java.util.Optional;
import java.util.Set;
import java.util.regex.Pattern;
import org.springframework.stereotype.Service;

/**
 * Releases and rollbacks as spec writes on an InferenceDeployment.
 *
 * <p>The controller already turns a spec change into a rollout and reports it in the object's status, so this class
 * only decides what to write and whether the caller may write it.
 * The rollback target lives on the object it belongs to, so a reader of the object sees the same history this API acts
 * on and there is no second store to fall out of step with it.
 */
@Service
public class ModelReleaseService implements ModelReleaseUseCase {

    /** The CRD's rule for an InferenceDeployment name: a DNS-1035 label, because the controller names a Service after it. */
    private static final Pattern NAME = Pattern.compile("[a-z]([-a-z0-9]{0,61}[a-z0-9])?");

    /** A namespace name: a DNS-1123 label. */
    private static final Pattern NAMESPACE = Pattern.compile("[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?");

    /**
     * The label by which an object's owner hands its releases to this API, and the value that names it.
     * The API never sets it, because an API that marked what it was asked to write would own whatever it is called on.
     */
    public static final String OWNER_LABEL = "platform.lkhun9311.github.io/release-owner";

    public static final String OWNER = "control-api";

    private final InferenceDeployments deployments;
    private final TenantNamespaces namespaces;
    private final ReleaseJournal journal;
    private final Access access;

    public ModelReleaseService(
            InferenceDeployments deployments, TenantNamespaces namespaces, ReleaseJournal journal, Access access) {
        this.deployments = deployments;
        this.namespaces = namespaces;
        this.journal = journal;
        this.access = access;
    }

    @Override
    public ReleaseResult create(ReleaseAttempt attempt) {
        Caller caller = attempt.caller();
        ModelRelease requested = attempt.requested();
        ReleaseIntent intent = attempt.intent();
        requireRef(attempt.namespace(), attempt.name());
        attempt.inNamespaceOf(authorize(caller, attempt.namespace(), true));
        intent.requireUsable(false);
        if (requested.storageUri().isBlank()) {
            throw new InvalidRequestException("release.storage_uri is required");
        }
        ReleaseOperation.Key operation = operationOf("create", caller, intent, requested);
        DeploymentState state = findOwned(attempt);
        attempt.read(state);
        Optional<ReleaseResult> done = finished(state, operation, intent);
        if (done.isPresent()) {
            attempt.replayed(done.get());
            return done.get();
        }
        requireExpected(state, intent);
        requireWritable(state);
        if (!requested.modelRevision().isEmpty() && !state.hasEngine()) {
            throw new InvalidRequestException("release.model_revision needs spec.engine, which this deployment does not set");
        }
        RolloutStatus s = state.status();
        // A release on top of an unfinished one would keep the unfinished one as the rollback target, so rolling back
        // could return to a release that never served.
        if (s.stateFor(s.generation()) != RolloutState.READY) {
            throw new ReleaseStateException("the deployment is not Ready at generation " + s.generation()
                    + " (phase " + s.phase() + ", observed " + s.observedGeneration()
                    + "); wait for its rollout or roll it back");
        }
        ModelRelease target = new ModelRelease(
                requested.id(),
                requested.storageUri(),
                requested.image().isEmpty() ? state.spec().image() : requested.image(),
                requested.modelRevision().isEmpty() ? state.spec().modelRevision() : requested.modelRevision());
        if (target.servesSameAs(state.spec())) {
            throw new ReleaseUnchangedException("the deployment already serves this release");
        }
        return write(attempt, state, target, state.serving(), operation);
    }

    @Override
    public ReleaseResult rollback(ReleaseAttempt attempt) {
        Caller caller = attempt.caller();
        ReleaseIntent intent = attempt.intent();
        requireRef(attempt.namespace(), attempt.name());
        attempt.inNamespaceOf(authorize(caller, attempt.namespace(), true));
        intent.requireUsable(true);
        ReleaseOperation.Key operation = operationOf("rollback", caller, intent, new ModelRelease("", "", "", ""));
        DeploymentState state = findOwned(attempt);
        attempt.read(state);
        Optional<ReleaseResult> done = finished(state, operation, intent);
        if (done.isPresent()) {
            attempt.replayed(done.get());
            return done.get();
        }
        requireExpected(state, intent);
        requireWritable(state);
        ModelRelease previous = state.previous();
        if (previous == null) {
            throw new ReleaseStateException("no release is kept to roll back to");
        }
        // The kept release preceded the recorded one; once the spec was changed outside this API, it is no longer
        // what preceded the release that runs, and restoring it would overwrite that change with unrelated history.
        // The model name is part of it, because the gateway routes by that name, and the kept weights restored under
        // another name would serve another route.
        if (!state.recordedStillServes()) {
            throw new ReleaseStateException(
                    "the spec was changed outside this API since the last release, so the kept release did not precede it");
        }
        if (!previous.modelRevision().isEmpty() && !state.hasEngine()) {
            throw new ReleaseStateException("the kept release names a model revision, and spec.engine has since been removed");
        }
        // The kept release was saved without an engine, so it names no revision to put back, and the write would leave
        // the engine's current revision beside the kept model: a combination nobody released.
        if (previous.modelRevision().isEmpty() && state.hasEngine()) {
            throw new ReleaseStateException("the kept release has no engine revision, and spec.engine has since been added");
        }
        if (previous.servesSameAs(state.spec())) {
            throw new ReleaseUnchangedException("the deployment already serves the kept release");
        }
        // The rollback is allowed in any rollout state, because a release that never becomes Ready is what it is for.
        // The rolled-back release is not kept, so a second rollback cannot bounce between the two.
        return write(attempt, state, previous, null, operation);
    }

    /** The key the object remembers this request under, or null when the caller named no operation. */
    private static ReleaseOperation.Key operationOf(
            String kind, Caller caller, ReleaseIntent intent, ModelRelease requested) {
        return intent.namesOperation() ? ReleaseOperation.Key.of(kind, caller.name(), intent, requested) : null;
    }

    /**
     * The first result of an operation the object remembers, whatever happened to the object since.
     * It is looked up before any rule about the object's state, because the write those rules guard is already done and
     * its own effect, such as a rollout still running, would refuse the retry.
     * Only the object the caller expects can have done it, so an operation found on another one, as a restored backup
     * can leave it, is not an answer.
     */
    private static Optional<ReleaseResult> finished(
            DeploymentState state, ReleaseOperation.Key operation, ReleaseIntent intent) {
        if (operation == null || !intent.expectedUid().equals(state.status().uid())) {
            return Optional.empty();
        }
        return state.operation(operation.id()).map(first -> {
            if (!first.key().equals(operation)) {
                throw new InvalidRequestException("operation_id was already used for a different request");
            }
            // The operation was written, so it must not be written again, also where the generation still is the
            // expected one and the precondition would let it through.
            if (first.generation() == 0) {
                throw unknownOutcome(state, intent, "");
            }
            return answer(state, first);
        });
    }

    private static ReleaseResult answer(DeploymentState state, ReleaseOperation o) {
        return new ReleaseResult(state.namespace(), state.name(), o.generation(), o.current(), o.previous(),
                state.status().uid(), o.key().id());
    }

    /** The first call may have been written, and the caller is told exactly that and not that its release was refused. */
    private static ConcurrentReleaseException unknownOutcome(DeploymentState state, ReleaseIntent intent, String why) {
        return new ConcurrentReleaseException(why + "the InferenceDeployment does not show what became of operation "
                + intent.operationId() + "; if this repeats an earlier call, that call's outcome is unknown: read the"
                + " object's spec and generation (kubectl get inferencedeployment " + state.name() + " -n "
                + state.namespace() + " -o yaml) before deciding again");
    }

    /**
     * The caller names the release its decision was made on, so one another caller made since is not replaced or
     * reverted in its place.
     * It is checked before the object's other rules, because a mismatch means the decision itself is out of date.
     */
    private static void requireExpected(DeploymentState state, ReleaseIntent intent) {
        if (intent.matches(state.status())) {
            return;
        }
        String now = "the InferenceDeployment is no longer at the release this call expects (now generation "
                + state.status().generation() + ")";
        throw intent.namesOperation()
                ? unknownOutcome(state, intent, now + "; ")
                : new ConcurrentReleaseException(now + "; read it again before deciding");
    }

    /**
     * A release names an address and no digest, so on a pinned model it would leave the old digest beside the new address.
     * The download would then fail its check, and under the default rollout the engine that served is gone by then.
     */
    private static void requireAddressKeptUnderDigest(DeploymentState state, ModelRelease target) {
        if (state.digestPinned() && !target.storageUri().equals(state.spec().storageUri())) {
            throw new ReleaseStateException("spec.model.manifestSHA256 pins the model this deployment serves, and a release does"
                    + " not carry a digest, so another storage_uri would fail to download; a platform operator takes the"
                    + " releases back and changes spec.model.storageUri and spec.model.manifestSHA256 together");
        }
    }

    private ReleaseResult write(ReleaseAttempt attempt, DeploymentState state, ModelRelease target,
            ModelRelease previous, ReleaseOperation.Key operation) {
        requireAddressKeptUnderDigest(state, target);
        ReleaseIntent intent = attempt.intent();
        attempt.decided(target);
        // The intent is durable before anything is sent, so a crash from here on leaves a record to settle.
        // When it cannot be written the release is refused, because nothing could account for it afterwards.
        journal.intend(attempt);
        // From here the update may have been sent, so any end but the ones named below leaves the effect to the object.
        attempt.sending();
        final DeploymentState written;
        try {
            written = deployments.write(state, target, previous, operation, attempt.id(),
                    () -> reauthorize(attempt));
        } catch (NamespaceOwnerChangedException e) {
            attempt.refused();
            throw e;
        } catch (ConcurrentReleaseException e) {
            attempt.refused();
            // The change that got in first may be this same operation, sent to another replica or still in flight when
            // its caller gave up, and then its result is the answer and not a conflict.
            if (operation == null) {
                throw e;
            }
            DeploymentState now = findOwned(attempt);
            Optional<ReleaseResult> first = finished(now, operation, intent);
            if (first.isEmpty()) {
                requireExpected(now, intent);
                throw e;
            }
            attempt.replayed(first.get());
            return first.get();
        } catch (NotFoundException | InvalidRequestException | ReleaseDeniedException | ReleaseStateException
                | UpdateRefusedException e) {
            // Each of these is an answer: the apiserver refused the update, or a check before it did.
            attempt.refused();
            throw e;
        }
        attempt.applied(written);
        ReleaseResult asRead = result(written);
        // The first answer is taken from the record a retry will be answered from, so the two cannot differ.
        // Without room for the record, or when admission changed what was sent, there is no replay to agree with: the
        // answer is then the object the apiserver returned, and it says that a retry will not be recognised.
        // This is also the one place that can see a webhook take the record off the update, and the one limit of "at most
        // once": the object holds no trace of the operation then, so if the webhook also undid the spec change, a retry
        // is evaluated anew.
        // It is told and not refused, because the write is done; no check before it could know what admission will do.
        return Optional.ofNullable(operation).flatMap(o -> written.operation(o.id()))
                .filter(o -> o.key().equals(operation) && o.generation() != 0)
                .map(o -> answer(written, o))
                .orElse(asRead);
    }

    @Override
    public RolloutStatus status(Caller caller, String namespace, String name) {
        requireRef(namespace, name);
        authorize(caller, namespace, false);
        // The namespace may have passed to another tenant while the object was read, and the status carries that
        // tenant's UID and condition message, so the check is made again before anything is returned.
        Optional<DeploymentState> found = deployments.find(namespace, name);
        authorize(caller, namespace, false);
        DeploymentState state = present(found, namespace, name);
        // A finalizer can hold a deleted object readable with its Ready status while its replicas go away.
        // The stream ends on READY, so a reading from such an object is refused instead of reported.
        requireNotDeleting(state);
        return state.status();
    }

    /**
     * An admin acts in any namespace; a tenant-bound caller only in the namespace its tenant's GPUQuotaPolicy targets,
     * and only when that namespace's tenant label names the same tenant.
     * The permission is Access's, asked first for every namespace at once and then for the caller's own tenant.
     * It runs before the object is read, so a refusal is the same whether or not the deployment exists.
     * It also refuses a namespace being deleted, for an admin as well, from the same read of the namespace that names
     * its owner.
     *
     * @return the tenant that owns the namespace, or null when it has none
     */
    private String authorize(Caller caller, String namespace, boolean write) {
        if (caller == null) {
            throw new ReleaseDeniedException();
        }
        Optional<TenantNamespaces.Namespace> ns = access.canUseReleases(caller, null, write)
                ? namespaces.namespace(namespace)
                : Optional.of(authorizeTenant(caller, namespace, write));
        // A namespace being deleted refuses every new Pod, while its InferenceDeployment stays readable and writable.
        // A release written there would be reported for a generation that can never roll out, and a Ready read there
        // is about to disappear with the namespace.
        // A tenant caller reaches this only once the same response named it the owner, so it learns nothing about a
        // namespace it may not act in.
        if (ns.map(TenantNamespaces.Namespace::terminating).orElse(false)) {
            throw new ReleaseStateException("namespace " + namespace + " is being deleted");
        }
        return ns.map(TenantNamespaces.Namespace::tenant).orElse(null);
    }

    /** The tenant rules of authorize; returns the namespace read that named the caller's tenant as its owner. */
    private TenantNamespaces.Namespace authorizeTenant(Caller caller, String namespace, boolean write) {
        String tenant = caller.tenant();
        // A usage-reader is bound to no tenant, so it has no namespace and is refused here.
        if (tenant == null) {
            throw new ReleaseDeniedException();
        }
        // The role rule needs nothing from the cluster, so it runs first: a caller who may never write is refused the
        // same way during an apiserver outage, rather than told the cluster is unavailable.
        if (!access.canUseReleases(caller, tenant, write)) {
            throw new ReleaseDeniedException();
        }
        // Both rules below read one list, so they cannot disagree about a cluster whose policies change between reads.
        TenantNamespaces.Policies policies = namespaces.read();
        if (!policies.namespaceOf(tenant).map(namespace::equals).orElse(false)) {
            throw new ReleaseDeniedException();
        }
        // Routing to a namespace is not owning it: two tenants' policies may target one namespace, and a release there
        // replaces what the other tenant is served.
        // So a write needs every policy targeting the namespace to be this tenant's, and a shared one is left to admins.
        if (write && !policies.tenantsTargeting(namespace).equals(Set.of(tenant))) {
            throw new ReleaseDeniedException();
        }
        // A policy can be provisioned against a namespace another tenant owns, and routing alone would then hand that
        // tenant's deployments to this one, so the namespace's own tenant label must name this tenant as well.
        TenantNamespaces.Namespace ns = namespaces.namespace(namespace).orElse(null);
        if (ns == null || !tenant.equals(ns.tenant())) {
            throw new ReleaseDeniedException();
        }
        return ns;
    }

    /**
     * Checks the namespace rule again just before the update is sent, after the adapter's last read of the object.
     * The write is conditional on the object's version, which says nothing about the policies, so a namespace handed
     * to another tenant between the first check and the update would otherwise be written by the tenant that held it.
     * What is left is the time between this read of the policies and the update, which the apiserver gives no way to
     * close across two objects.
     */
    private void reauthorize(ReleaseAttempt attempt) {
        requireSameOwner(attempt, authorize(attempt.caller(), attempt.namespace(), true));
    }

    /**
     * The audit trail files the call under the tenant that owned the namespace when it began.
     * A tenant's own call ends with the namespace, but an admin may write for the next owner as well, and that write
     * would stand in the history of the one before and be missing from the one it was made for.
     */
    private static void requireSameOwner(ReleaseAttempt attempt, String owner) {
        if (!Objects.equals(attempt.tenant(), owner)) {
            throw new NamespaceOwnerChangedException("the namespace changed its owner during this call, and nothing was written;"
                    + " check whose deployment it is before deciding again");
        }
    }

    /**
     * Refuses a write this API cannot stand behind.
     * Argo CD puts a tracked object back to Git on its next sync, so a release there would be undone.
     * An object that does not name this API as its release owner belongs to whatever applied it, which would undo a
     * release the same way, and nothing on the object has to say what that is.
     * A deployment the controller calls Ready with no ready replica is scaled to zero: a release there has no rollout
     * to follow, and its stream would report READY while nothing serves the new revision.
     */
    private static void requireWritable(DeploymentState state) {
        requireNotDeleting(state);
        boolean owned = OWNER.equals(state.releaseOwner());
        // Tracking is checked first, so a tracked object without the label is not told to add one.
        if (state.trackedBy() != null && owned) {
            throw new ReleaseStateException("this InferenceDeployment has two owners: the label " + OWNER_LABEL + "=" + OWNER
                    + " and Argo CD (" + state.trackedBy() + "); remove the label or take it out of the Application");
        }
        if (state.trackedBy() != null) {
            throw new ReleaseStateException("Argo CD tracks this InferenceDeployment (" + state.trackedBy()
                    + "); release it through its Git source, or take it out of the Application first");
        }
        if (!owned) {
            throw new ReleaseStateException("this API does not own the InferenceDeployment's releases ("
                    + (state.releaseOwner() == null ? "it carries no release owner label"
                            : "its release owner is \"" + state.releaseOwner() + "\"")
                    + "); its owner hands them over with the label " + OWNER_LABEL + "=" + OWNER);
        }
        // A fixed target of zero is refused as soon as the spec says so, before the controller has drained and
        // reported it; under an autoscaler or an external owner only the reported state can tell.
        if (state.fixedZero()) {
            throw new ReleaseStateException(
                    "spec.replicas is 0, so no replica would serve the release; scale it up first");
        }
        RolloutStatus s = state.status();
        if (s.stateFor(s.generation()) == RolloutState.READY && s.readyReplicas() == 0) {
            throw new ReleaseStateException(
                    "the deployment is scaled to zero, so no replica would serve the release; scale it up first");
        }
    }

    /**
     * Reads the object, then checks the namespace rule again before saying whether it exists.
     * A missing name answered before that check would tell the tenant that just lost the namespace which names exist.
     */
    private DeploymentState findOwned(ReleaseAttempt attempt) {
        Optional<DeploymentState> state = deployments.find(attempt.namespace(), attempt.name());
        reauthorize(attempt);
        return present(state, attempt.namespace(), attempt.name());
    }

    private static DeploymentState present(Optional<DeploymentState> state, String namespace, String name) {
        return state.orElseThrow(
                () -> new NotFoundException("InferenceDeployment " + namespace + "/" + name + " not found"));
    }

    /**
     * Both parts are checked as Kubernetes names before anything is looked up.
     * The client puts them into the request path, so a slash, a dot segment or a query string in either could address
     * another object, or change the request, after the namespace check had approved the literal value.
     */
    private static void requireRef(String namespace, String name) {
        if (namespace == null || namespace.isBlank() || name == null || name.isBlank()) {
            throw new InvalidRequestException("deployment.namespace and deployment.name are required");
        }
        if (!NAMESPACE.matcher(namespace).matches()) {
            throw new InvalidRequestException("deployment.namespace is not a namespace name (a DNS-1123 label)");
        }
        if (!NAME.matcher(name).matches()) {
            throw new InvalidRequestException("deployment.name is not an InferenceDeployment name (a DNS-1035 label)");
        }
    }

    /**
     * A finalizer can keep an object whose deletion has begun readable, and its status may still say Ready.
     * A release written there would be reported as done on an object that is about to disappear.
     */
    private static void requireNotDeleting(DeploymentState state) {
        if (state.deleting()) {
            throw new ReleaseStateException("the InferenceDeployment is being deleted");
        }
    }

    private static ReleaseResult result(DeploymentState w) {
        // The write is conditional on the version read, which already had no deletion, so this only catches an
        // apiserver that answered the update with a deletion it did not refuse; it is checked rather than assumed.
        requireNotDeleting(w);
        return new ReleaseResult(
                w.namespace(), w.name(), w.status().generation(), w.serving(), w.previous(), w.status().uid(), "");
    }
}
