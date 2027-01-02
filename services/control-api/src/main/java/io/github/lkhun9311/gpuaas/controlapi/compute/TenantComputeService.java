package io.github.lkhun9311.gpuaas.controlapi.compute;

import io.github.lkhun9311.gpuaas.controlapi.compute.port.TenantCompute;
import io.github.lkhun9311.gpuaas.controlapi.compute.port.TenantComputeQuery;
import io.github.lkhun9311.gpuaas.controlapi.release.NoTenantNamespaceException;
import io.github.lkhun9311.gpuaas.controlapi.release.OwnNamespace;
import io.github.lkhun9311.gpuaas.controlapi.tenant.TenantService;
import java.time.OffsetDateTime;
import java.util.Comparator;
import java.util.function.Function;
import org.springframework.stereotype.Service;

/** Reads a tenant's own namespace and says of what is there what the tenant may know. */
@Service
public class TenantComputeService implements TenantComputeQuery {

    private static final String TELL = "Tell a platform administrator the job's name.";

    private final TenantCompute cluster;
    private final TenantService tenants;

    public TenantComputeService(TenantCompute cluster, TenantService tenants) {
        this.cluster = cluster;
        this.tenants = tenants;
    }

    private <T> OwnNamespace<T> own(String tenant, Function<String, T> read) {
        tenants.require(tenant);
        return OwnNamespace.read(cluster.namespaces(), tenant, read);
    }

    @Override
    public TrainingJobList trainingJobs(String tenant) {
        var read = own(tenant, cluster::jobs);
        return new TrainingJobList(read.found().truncated(), read.found().items().stream()
                .sorted(Comparator.comparing(TenantCompute.Job::createdAt, Comparator.nullsLast(Comparator.<OffsetDateTime>reverseOrder()))
                        .thenComparing(TenantCompute.Job::name))
                .map(j -> shown(j, read.terminating()))
                .toList());
    }

    private static TrainingJob shown(TenantCompute.Job j, boolean terminating) {
        Verdict v = j.deleting() || terminating ? Verdict.REMOVING : verdict(j);
        return new TrainingJob(j.name(), j.queue(), v.state, j.pods(), j.gpusPerPod(), (long) j.pods() * j.gpusPerPod(),
                j.readyRanks(), j.attempts(), j.maxRestarts(), j.createdAt(), j.admittedAt(), j.runningAt(), j.secondsToStart(),
                j.changedAt(), v.code == null ? null : new JobReason(v.code, v.message, v.action));
    }

    /** The controller's words, turned into what the tenant can use; the controller's message is never looked at. */
    static Verdict verdict(TenantCompute.Job j) {
        return switch (j.phase()) {
            case "" -> Verdict.NOT_PICKED_UP;
            case "Pending" -> Verdict.WAITING;
            case "Admitted" -> Verdict.STARTING;
            case "Running" -> Verdict.RUNNING;
            case "Succeeded" -> Verdict.SUCCEEDED;
            case "Failed" -> switch (j.syncProblem()) {
                case "" -> Verdict.FAILED;
                case "JobConflict" -> Verdict.NAME_TAKEN;
                case "JobInvalid" -> Verdict.NOT_ACCEPTED;
                case "RestartsExhausted" -> Verdict.RESTARTS_USED_UP;
                default -> Verdict.FAILED_UNKNOWN;
            };
            default -> Verdict.UNKNOWN;
        };
    }

    enum Verdict {
        NOT_PICKED_UP(JobState.WAITING, JobCode.NOT_PICKED_UP, "The platform has not looked at it yet.",
                "Wait a minute. If it stays like this, tell a platform administrator the job's name."),
        WAITING(JobState.WAITING, JobCode.WAITING_FOR_QUOTA, "It is in its queue and has no GPUs yet.",
                "Wait. It starts by itself when the queue has room. Stopping another job of your tenant can make room."),
        STARTING(JobState.STARTING, JobCode.STARTING, "It has its GPUs, and its Pods are starting.",
                "Wait. Pulling a large image takes several minutes."),
        RUNNING(JobState.RUNNING, null, null, null),
        SUCCEEDED(JobState.SUCCEEDED, null, null, null),
        FAILED(JobState.FAILED, JobCode.JOB_FAILED, "It started and ended with an error.",
                "Read the job's own log, correct it and submit it again under a new name."),
        NAME_TAKEN(JobState.FAILED, JobCode.NAME_TAKEN, "Something else in your tenant already has its name.",
                "Submit it again under another name."),
        NOT_ACCEPTED(JobState.FAILED, JobCode.NOT_ACCEPTED, "The cluster did not accept the job as it is written.",
                "Check its resources and volumes and submit it again. If you find nothing, tell a platform administrator the job's name."),
        RESTARTS_USED_UP(JobState.FAILED, JobCode.RESTARTS_USED_UP, "It was started again as often as it allows and failed each time.",
                "Read the job's own log before you submit it again."),
        FAILED_UNKNOWN(JobState.FAILED, JobCode.UNKNOWN, "It failed, and the platform gave no reason that can be explained here.", TELL),
        REMOVING(JobState.REMOVING, JobCode.BEING_REMOVED, "It is being removed.", "Nothing to do."),
        UNKNOWN(JobState.UNKNOWN, JobCode.UNKNOWN, "The platform says nothing of it that can be explained here.", TELL);

        private final JobState state;
        private final JobCode code;
        private final String message;
        private final String action;

        Verdict(JobState state, JobCode code, String message, String action) {
            this.state = state;
            this.code = code;
            this.message = message;
            this.action = action;
        }
    }

    @Override
    public TenantQueueList queues(String tenant) {
        var read = own(tenant, cluster::queues).found();
        return new TenantQueueList(read.truncated(), read.items().stream()
                .sorted(Comparator.comparing(TenantCompute.Queue::name))
                .map(TenantComputeService::shown)
                .toList());
    }

    private static TenantQueue shown(TenantCompute.Queue q) {
        QueueState state = q.active() == null ? QueueState.UNKNOWN : q.active() ? QueueState.OPEN : QueueState.CLOSED;
        return new TenantQueue(q.name(), state, q.gpusUsed(), q.waiting(), q.admitted(), switch (state) {
            case OPEN -> null;
            case CLOSED -> "It lets no job start now. Tell a platform administrator the queue's name.";
            case UNKNOWN -> "The platform has not looked at it yet, so its numbers are not known.";
        });
    }

    @Override
    public TenantQuota quota(String tenant) {
        // The policy that named the namespace can go while it is read, and then there is no quota to show either.
        var q = own(tenant, ns -> cluster.quota(tenant, ns)).found().orElseThrow(NoTenantNamespaceException::new);
        QuotaState state = switch (q.phase()) {
            case "Synced" -> QuotaState.ACTIVE;
            case "", "Pending" -> QuotaState.PENDING;
            default -> QuotaState.PROBLEM;
        };
        return new TenantQuota(state, q.gpuLimit(), q.gpusUsed(), q.fromQueue() ? UsedFrom.TRAINING_QUEUE : UsedFrom.NAMESPACE,
                q.requestsPerMinute(), q.burst(), q.maxOutputTokens(), q.maxOpenRequests(), switch (state) {
                    case ACTIVE -> null;
                    case PENDING -> "The platform is still setting this quota up.";
                    case PROBLEM -> "The platform could not set this quota up in full. Tell a platform administrator.";
                });
    }
}
