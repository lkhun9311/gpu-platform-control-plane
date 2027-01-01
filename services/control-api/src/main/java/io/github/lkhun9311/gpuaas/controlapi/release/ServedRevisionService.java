package io.github.lkhun9311.gpuaas.controlapi.release;

import io.github.lkhun9311.gpuaas.controlapi.release.EngineCommandLine.Fetched;
import io.github.lkhun9311.gpuaas.controlapi.release.EngineCommandLine.Grammar;
import io.github.lkhun9311.gpuaas.controlapi.release.EngineCommandLine.Started;
import io.github.lkhun9311.gpuaas.controlapi.release.ServedCheck.Verdict;
import io.github.lkhun9311.gpuaas.controlapi.release.port.EnginePods;
import io.github.lkhun9311.gpuaas.controlapi.release.port.EnginePods.EnginePod;
import io.github.lkhun9311.gpuaas.controlapi.release.port.InferenceDeployments;
import io.github.lkhun9311.gpuaas.controlapi.release.port.ModelReleaseUseCase;
import io.github.lkhun9311.gpuaas.controlapi.release.port.ServedModels;
import io.github.lkhun9311.gpuaas.controlapi.release.port.ServedRevisionUseCase;
import io.github.lkhun9311.gpuaas.controlapi.security.Caller;
import java.util.ArrayList;
import java.util.List;
import java.util.Optional;
import java.util.Set;
import java.util.regex.Pattern;
import java.util.stream.Collectors;
import java.util.stream.Stream;
import org.springframework.stereotype.Service;

/**
 * Compares what each serving replica says with the release.
 *
 * <p>Two witnesses are asked, because neither is enough.
 * The engine, reached through the gateway, shows that this replica answers the tenant's requests and which address it
 * loaded, but vLLM names no revision.
 * The Pod's own object shows the image, the address and the revision the process was started with, but not that it
 * answers.
 * docs/superpowers/specs/2026-12-26-served-revision-check-design.md has the reasons and the limits.
 */
@Service
public class ServedRevisionService implements ServedRevisionUseCase {

    /** A hub commit, as the CRD requires of modelRevision; a branch or a tag can be moved. */
    private static final Pattern COMMIT = Pattern.compile("[0-9a-f]{40}");

    private final ModelReleaseUseCase releases;
    private final InferenceDeployments deployments;
    private final ServedModels served;
    private final EnginePods pods;

    public ServedRevisionService(
            ModelReleaseUseCase releases, InferenceDeployments deployments, ServedModels served, EnginePods pods) {
        this.releases = releases;
        this.deployments = deployments;
        this.served = served;
        this.pods = pods;
    }

    @Override
    public ServedCheck check(Caller caller, String namespace, String name, RolloutStatus at, TenantApiKey tenantApiKey) {
        if (!served.configured()) {
            return ServedCheck.impossible("no gateway is configured (control-api.grpc.release-gateway-url), so what is served was not checked");
        }
        if (tenantApiKey.absent()) {
            return ServedCheck.impossible("the request carries no tenant_api_key, so what is served was not checked");
        }
        Optional<DeploymentState> found = deployments.find(namespace, name);
        if (found.isEmpty() || !found.get().status().equals(at)) {
            return ServedCheck.unverified("the deployment changed while it was being checked");
        }
        ServedCheck check;
        try {
            check = compare(found.get(), served.ask(tenantApiKey, name));
        } catch (ServedModels.NotAnsweredException | EnginePods.NotReadableException e) {
            check = ServedCheck.unverified(e.getMessage());
        }
        // The replicas answered for the object as it was read before them.
        // Another release, a scale-up or a loss of the namespace since then is seen by this read, which decides the
        // caller's right again as well.
        if (!releases.status(caller, namespace, name).equals(at)) {
            return ServedCheck.unverified("the deployment changed while it was being checked");
        }
        return check;
    }

    private ServedCheck compare(DeploymentState state, ServedModels.Answer answer) {
        RolloutStatus at = state.status();
        // A key of another tenant reaches a deployment of the same name in that tenant's namespace.
        if (!answer.namespace().equals(state.namespace()) || !answer.name().equals(state.name())) {
            return ServedCheck.unverified("the tenant_api_key does not reach this deployment through the gateway");
        }
        if (!answer.uid().equals(at.uid()) || answer.generation() != at.generation()
                || !answer.model().equals(state.modelName())) {
            return ServedCheck.unverified("the gateway does not route by generation " + at.generation() + " yet");
        }
        List<ServedReplica> replicas = new ArrayList<>();
        Verdict worst = Verdict.MATCHES;
        List<String> reasons = new ArrayList<>();
        for (ServedModels.Replica r : answer.replicas()) {
            Judged j = judge(state, r);
            replicas.add(j.replica());
            if (j.verdict() != Verdict.MATCHES) {
                reasons.add(r.pod() + (r.draining() ? " (being deleted): " : ": ") + j.replica().reason());
            }
            // A replica known to serve something else is a firmer finding than one nobody could ask.
            if (j.verdict() == Verdict.MISMATCH || worst == Verdict.MATCHES) {
                worst = j.verdict();
            }
        }
        // A Pod being deleted must agree as well, because it still answers, and it stands in for no replica that is missing.
        // A Pod asked at two addresses is one replica, and is draining when either answer says so.
        Set<String> draining = answer.replicas().stream().filter(ServedModels.Replica::draining)
                .map(ServedModels.Replica::podUid).collect(Collectors.toSet());
        long distinct = answer.replicas().stream().map(ServedModels.Replica::podUid).filter(u -> !draining.contains(u)).distinct().count();
        if (worst != Verdict.MISMATCH && (distinct == 0 || distinct < at.readyReplicas())) {
            worst = Verdict.UNVERIFIED;
            reasons.add("the gateway reached " + distinct + " replica(s); the controller counts "
                    + at.readyReplicas() + " ready");
        }
        // A request can go where nobody was asked, so what the others said does not speak for the deployment.
        if (!answer.uncovered().isEmpty()) {
            worst = worst == Verdict.MISMATCH ? worst : Verdict.UNVERIFIED;
            reasons.add("the gateway could not ask everything a request can reach: " + String.join(", ", answer.uncovered()));
        }
        // Replicas that all serve the release serve nobody while the gateway refuses the requests to them.
        // It takes nothing from what a replica said, so a mismatch stays one.
        if (!answer.refusal().isEmpty()) {
            worst = worst == Verdict.MISMATCH ? worst : Verdict.UNVERIFIED;
            reasons.add("the gateway refuses requests to this deployment (" + answer.refusal() + ")");
        }
        return new ServedCheck(worst, String.join("; ", reasons), true, List.copyOf(replicas));
    }

    private record Judged(Verdict verdict, ServedReplica replica) {
    }

    private Judged judge(DeploymentState state, ServedModels.Replica r) {
        EnginePod pod = pods.find(state.namespace(), r.pod()).filter(p -> p.uid().equals(r.podUid())).orElse(null);
        EnginePods.Container serving = pod == null ? EnginePods.Container.NONE : pod.serving();
        Started started = started(state, serving);
        String revision = !r.revision().isEmpty() ? r.revision() : started.revision();
        Finding f = finding(state, r, pod, started);
        return new Judged(f.verdict(), new ServedReplica(r.pod(), r.podUid(), f.verdict() == Verdict.MATCHES, f.reason(),
                r.artifact(), revision, serving.image(), serving.imageId(), f.verdict() == Verdict.MISMATCH));
    }

    /** What the serving container was started with, by the grammar the controller rendered this deployment's engine in. */
    private static Started started(DeploymentState state, EnginePods.Container serving) {
        // The CRD requires a revision of either engine, so one without it is another engine, which has no grammar here.
        if (state.hasEngine() && state.spec().modelRevision().isEmpty()) {
            return new Started("", "", "", "its engine is not one whose command line this service reads");
        }
        return switch (state.engine()) {
            case TRITON -> TritonRepository.started(serving);
            case VLLM -> EngineCommandLine.started(Grammar.VLLM, serving.command(), serving.arguments());
            default -> EngineCommandLine.started(Grammar.GENERIC, serving.command(), serving.arguments());
        };
    }

    private record Finding(Verdict verdict, String reason) {
        static Finding mismatch(String reason) {
            return new Finding(Verdict.MISMATCH, reason);
        }

        static Finding unproven(String reason) {
            return new Finding(Verdict.UNVERIFIED, reason);
        }
    }

    private Finding finding(DeploymentState state, ServedModels.Replica r, EnginePod pod, Started started) {
        ModelRelease want = state.spec();
        boolean triton = state.engine() == DeploymentState.Engine.TRITON;
        // The one address the controller hands the engine: it takes the scheme of an hf:// address off for a rendered engine
        // and for no other.
        String wantAddress = state.hasEngine() ? withoutHubScheme(want.storageUri()) : want.storageUri();
        // A model the platform downloads is held to its manifest and loaded from a directory, which has no revision.
        String wantRevision = state.digestPinned() ? "" : want.modelRevision();
        if (r.answered() && !state.digestPinned() && namesAnAddress(r, state.modelName()) && !r.artifact().equals(wantAddress)) {
            return Finding.mismatch("the engine serves " + r.artifact() + ", not " + wantAddress);
        }
        if (r.answered() && !wantRevision.isEmpty() && !r.revision().isEmpty() && !r.revision().equals(wantRevision)) {
            return Finding.mismatch("the engine serves revision " + r.revision() + ", not " + wantRevision);
        }
        if (pod == null) {
            return Finding.unproven(r.answered() ? "its Pod is gone or was replaced" : unanswered(r));
        }
        if (pod.serving().equals(EnginePods.Container.NONE)) {
            return Finding.unproven("its Pod has not exactly one container that serves");
        }
        if (!pod.serving().image().equals(want.image())) {
            return Finding.mismatch("its Pod runs image " + pod.serving().image() + ", not " + want.image());
        }
        if (state.digestPinned()) {
            // The manifest says what was downloaded, and the directory in both command lines ties that to the engine.
            Fetched fetched = EngineCommandLine.fetched(pod.fetcher().command(), pod.fetcher().arguments());
            if (!fetched.unplaced().isEmpty()) {
                return Finding.unproven("its downloader's command line cannot be read: " + fetched.unplaced());
            }
            if (!fetched.uri().equals(want.storageUri())) {
                return Finding.mismatch("its Pod downloaded " + fetched.uri() + ", not " + want.storageUri());
            }
            if (!fetched.manifestSha256().equals(state.manifestSha256())) {
                return Finding.mismatch("its Pod downloaded manifest " + fetched.manifestSha256() + ", not " + state.manifestSha256());
            }
            wantAddress = fetched.directory();
            if (r.answered() && !r.artifact().isEmpty() && !r.artifact().equals(state.modelName()) && !r.artifact().equals(wantAddress)) {
                return Finding.mismatch("the engine serves " + r.artifact() + ", not the downloaded " + wantAddress);
            }
        }
        if (!started.unplaced().isEmpty()) {
            return Finding.unproven((triton ? "" : "its command line cannot be read: ") + started.unplaced());
        }
        if (!started.address().equals(wantAddress)) {
            return Finding.mismatch("its engine was started with model " + started.address() + ", not " + wantAddress);
        }
        if (!started.servedName().equals(state.modelName())) {
            return Finding.mismatch("its engine was started to serve " + started.servedName() + ", not " + state.modelName());
        }
        if (!wantRevision.isEmpty() && !started.revision().isEmpty() && !started.revision().equals(wantRevision)) {
            return Finding.mismatch("its engine was started with revision " + started.revision() + ", not " + wantRevision);
        }
        if (!r.answered()) {
            return Finding.unproven(unanswered(r));
        }
        if (!wantRevision.isEmpty() && started.revision().isEmpty()) {
            return Finding.unproven("its " + (triton ? "model.json" : "command line") + " names no revision");
        }
        if (!state.digestPinned() && r.artifact().startsWith("/") && !r.artifact().equals(wantAddress)) {
            return Finding.unproven("the engine loaded the directory " + r.artifact() + ", and no manifest says what is in it");
        }
        if (r.artifact().equals(state.modelName()) && !r.artifact().equals(wantAddress)) {
            return Finding.unproven("the engine gives its served name where the address it loaded belongs");
        }
        // A pinned download records the revision its files were copied from, so naming that one contradicts nothing.
        Optional<String> unasked = Stream.of(r.revision(), started.revision())
                .filter(v -> wantRevision.isEmpty() && !v.isEmpty() && !v.equals(want.modelRevision())).findFirst();
        if (unasked.isPresent()) {
            return Finding.unproven("it names revision " + unasked.get() + ", which the release does not");
        }
        // Last, because an address that proves nothing can still be refuted by any of the above.
        if (!namesItsContent(state)) {
            return Finding.unproven("no commit or manifest says what " + want.storageUri() + " holds, so equal names prove nothing");
        }
        return new Finding(Verdict.MATCHES, "");
    }

    /**
     * Whether the release's address names content, so that a replica that names the same address serves the same model.
     * It is asked for every runtime alike, and what the engine or its Pod says cannot make up for a no.
     * Three kinds do: a download held to its manifest, a hub repository at a commit, and a stub, whose address is the whole
     * model.
     * A directory, a bucket without a manifest and a repository without a commit can hold something else tomorrow under the
     * same name.
     */
    private static boolean namesItsContent(DeploymentState state) {
        String uri = state.spec().storageUri();
        return state.digestPinned()
                || uri.startsWith("hf://") && COMMIT.matcher(state.spec().modelRevision()).matches()
                || uri.startsWith("stub://");
    }

    private static String unanswered(ServedModels.Replica r) {
        return "the engine did not say what it serves (" + r.reason() + ")";
    }

    /**
     * Whether the engine's artifact is an address that can refute the release's.
     * SGLang repeats the served name there, and a served name can also be the repository of the release before, so that
     * case is left open instead of being read either way.
     * A directory is judged on its own, because it is evidence only where a manifest holds its files.
     */
    private static boolean namesAnAddress(ServedModels.Replica r, String modelName) {
        return !r.artifact().isEmpty() && !r.artifact().equals(modelName) && !r.artifact().startsWith("/");
    }

    private static String withoutHubScheme(String uri) {
        return uri.startsWith("hf://") ? uri.substring("hf://".length()) : uri;
    }
}
