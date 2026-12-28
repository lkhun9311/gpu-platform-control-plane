package io.github.lkhun9311.gpuaas.controlapi.release;

import static org.assertj.core.api.Assertions.assertThat;

import io.github.lkhun9311.gpuaas.controlapi.release.ServedCheck.Verdict;
import io.github.lkhun9311.gpuaas.controlapi.release.port.EnginePods.Container;
import io.github.lkhun9311.gpuaas.controlapi.release.port.EnginePods.EnginePod;
import io.github.lkhun9311.gpuaas.controlapi.release.port.EnginePods.GivenFile;
import io.github.lkhun9311.gpuaas.controlapi.release.port.InferenceDeployments;
import io.github.lkhun9311.gpuaas.controlapi.release.port.ModelReleaseUseCase;
import io.github.lkhun9311.gpuaas.controlapi.release.port.ServedModels;
import java.io.IOException;
import java.lang.reflect.Proxy;
import java.nio.file.Files;
import java.nio.file.Path;
import java.util.ArrayList;
import java.util.List;
import java.util.Map;
import java.util.Optional;
import java.util.TreeMap;
import java.util.TreeSet;
import java.util.regex.Pattern;
import java.util.stream.Stream;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.params.ParameterizedTest;
import org.junit.jupiter.params.provider.MethodSource;

/**
 * The design's table of evidence, one case or more for each row.
 * Every case but the matching ones is a match with one thing changed, so what decides it is that thing.
 */
class ServedEvidenceTest {

    /** The first holds the rows of every engine, the second those of Triton alone. */
    private static final List<Path> DESIGNS = Stream.of("2026-12-26-served-revision-check-design.md", "2026-12-28-triton-served-revision-design.md")
            .map(Path.of("../../docs/superpowers/specs")::resolve).toList();
    private static final String COMMIT = "a".repeat(40);
    private static final String OTHER_COMMIT = "b".repeat(40);
    private static final String DIGEST = "c".repeat(64);
    private static final Verdict MATCH = Verdict.MATCHES;
    private static final Verdict MISMATCH = Verdict.MISMATCH;
    private static final Verdict UNVERIFIED = Verdict.UNVERIFIED;

    /** What the release says, what the engine says and what its Pod shows; a null pod is one that is gone. */
    private record Case(String row, Verdict want, String reason, String uri, String revision, String manifest, boolean engine,
            boolean answered, String root, String reported, Container serving, Container fetcher, boolean podGone) {

        Case expect(String row, Verdict want, String reason) {
            return new Case(row, want, reason, uri, revision, manifest, engine, answered, root, reported, serving, fetcher, podGone);
        }

        Case release(String uri, String revision) {
            return new Case(row, want, reason, uri, revision, manifest, engine, answered, root, reported, serving, fetcher, podGone);
        }

        Case root(String root) {
            return new Case(row, want, reason, uri, revision, manifest, engine, answered, root, reported, serving, fetcher, podGone);
        }

        Case reports(String reported) {
            return new Case(row, want, reason, uri, revision, manifest, engine, answered, root, reported, serving, fetcher, podGone);
        }

        Case silent() {
            return new Case(row, want, reason, uri, revision, manifest, engine, false, "", "", serving, fetcher, podGone);
        }

        Case args(String line) {
            return serving(new Container(serving.image(), serving.imageId(), List.of(), List.of(line.split(" "))));
        }

        Case serving(Container serving) {
            return new Case(row, want, reason, uri, revision, manifest, engine, answered, root, reported, serving, fetcher, podGone);
        }

        Case fetcher(Container fetcher) {
            return new Case(row, want, reason, uri, revision, manifest, engine, answered, root, reported, serving, fetcher, podGone);
        }

        /** The rows of the Triton design, whose engine names neither an address nor a revision. */
        boolean triton() {
            return row.startsWith("T");
        }

        Case gone() {
            return new Case(row, want, reason, uri, revision, manifest, engine, answered, root, reported, serving, fetcher, true);
        }

        @Override
        public String toString() {
            return row + " " + reason;
        }
    }

    private static Container container(String image, String line) {
        return new Container(image, "sha256:1", List.of(), List.of(line.split(" ")));
    }

    private static String vllmLine(String model, String revision) {
        return model + " --served-model-name=chat --revision=" + revision;
    }

    /** A generic container given one address, which it repeats. */
    private static Case generic(String uri) {
        return new Case("", MATCH, "", uri, "", "", false, true, uri, "",
                container("engine:v1", "--model chat --model-path " + uri), Container.NONE, false);
    }

    private static final Case STUB = generic("stub://chat/r2");
    private static final Case VLLM = new Case("", MATCH, "", "hf://org/new", COMMIT, "", true, true, "org/new", "",
            container("engine:v1", vllmLine("org/new", COMMIT)), Container.NONE, false);
    private static final Case DOWNLOADED = new Case("", MATCH, "", "s3://b/new", COMMIT, DIGEST, true, true, "/model", "",
            container("engine:v1", "/model --served-model-name=chat"),
            container("fetch:v1", "--uri=s3://b/new --manifest-sha256=" + DIGEST + " --dir=/model"), false);

    private static final Case TRITON = new Case("T1", MATCH, "", "hf://org/model", COMMIT, "", true, true, "", "",
            TritonRepositoryTest.rendered(), Container.NONE, false);

    static Stream<Case> cases() {
        return Stream.concat(everyEngine(), triton());
    }

    private static Stream<Case> triton() {
        String model = "/models/chat/1/model.json";
        Container c = TRITON.serving();
        return Stream.of(
                TRITON,
                TRITON.serving(TritonRepositoryTest.model(COMMIT, OTHER_COMMIT)).expect("T2", MISMATCH, "started with revision b"),
                TRITON.release("hf://org/other", COMMIT).expect("T3", MISMATCH, "started with model org/model, not org/other"),
                TRITON.serving(new Container("engine:v0", "", c.command(), c.arguments(), c.files(), c.mounts()))
                        .expect("T4", MISMATCH, "runs image engine:v0"),
                TRITON.serving(new Container(c.image(), "", c.command(), c.arguments(), Map.of(
                        "/models/other/1/model.json", c.files().get(model), "/models/other/config.pbtxt", c.files().get("/models/chat/config.pbtxt")),
                        List.of("/models/other/1/model.json", "/models/other/config.pbtxt"))).expect("T5", MISMATCH, "started to serve other"),
                TRITON.serving(TritonRepositoryTest.with(c, model, new GivenFile(c.files().get(model).content(), "written later")))
                        .expect("T6", UNVERIFIED, "does not show what the engine read at " + model + ": written later"),
                TRITON.serving(new Container(c.image(), "", c.command(), c.arguments(), Map.of(), c.mounts()))
                        .expect("T7", UNVERIFIED, "does not show what " + model + " holds"),
                TRITON.serving(TritonRepositoryTest.model("\"revision\":\"" + COMMIT + "\",", ""))
                        .expect("T8", UNVERIFIED, "its model.json names no revision"),
                TRITON.serving(TritonRepositoryTest.model("\"dtype\"", "\"load_format\"")).expect("T9", UNVERIFIED, "\"load_format\""),
                TRITON.serving(TritonRepositoryTest.mounting("/models/chat/2")).expect("T10", UNVERIFIED, "also holds /models/chat/2"),
                TRITON.serving(new Container(c.image(), "", List.of("sh"), c.arguments(), c.files(), c.mounts()))
                        .expect("T11", UNVERIFIED, "command of its own"),
                TRITON.silent().expect("T12", UNVERIFIED, "did not say what it serves"),
                TRITON.gone().expect("T13", UNVERIFIED, "gone or was replaced"));
    }

    private static Stream<Case> everyEngine() {
        String unknown = "no commit or manifest says what";
        return Stream.of(
                VLLM.expect("A1", MATCH, ""),
                DOWNLOADED.expect("A2", MATCH, ""),
                STUB.expect("A3", MATCH, ""),
                generic("/model").expect("A4", UNVERIFIED, unknown),
                generic("/model").root("").expect("A4", UNVERIFIED, unknown),
                generic("hf://org/new").expect("A5", UNVERIFIED, unknown),
                VLLM.release("hf://org/new", "main").args(vllmLine("org/new", "main")).expect("A6", UNVERIFIED, unknown),
                generic("s3://b/new").expect("A7", UNVERIFIED, unknown),
                generic("https://host/new").expect("A7", UNVERIFIED, unknown),
                generic("models/new").expect("A7", UNVERIFIED, unknown),

                VLLM.silent().expect("N1", UNVERIFIED, "did not say what it serves"),
                VLLM.args("org/new --served-model-name=other --revision=" + COMMIT).expect("N2", MISMATCH, "started to serve other"),

                VLLM.root("org/old").expect("M1", MISMATCH, "the engine serves org/old"),
                STUB.root("stub://chat/r1").expect("M1", MISMATCH, "the engine serves stub://chat/r1"),
                VLLM.root("hf://org/new").expect("M2", MISMATCH, "the engine serves hf://org/new"),
                generic("hf://org/new").root("org/new").expect("M2", MISMATCH, "the engine serves org/new"),
                VLLM.root("").args(vllmLine("org/old", COMMIT)).expect("M3", MISMATCH, "started with model org/old"),
                STUB.root("").args("--model chat --model-path stub://chat/r1").expect("M3", MISMATCH, "started with model stub://chat/r1"),
                VLLM.root("").expect("M4", MATCH, ""),
                VLLM.root("chat").expect("M5", UNVERIFIED, "gives its served name"),
                VLLM.root("/model").expect("M6", UNVERIFIED, "loaded the directory /model"),

                DOWNLOADED.fetcher(container("f", "--uri=s3://b/old --manifest-sha256=" + DIGEST + " --dir=/model"))
                        .expect("D1", MISMATCH, "downloaded s3://b/old"),
                DOWNLOADED.fetcher(container("f", "--uri=s3://b/new --manifest-sha256=" + "d".repeat(64) + " --dir=/model"))
                        .expect("D2", MISMATCH, "downloaded manifest d"),
                DOWNLOADED.root("/old").expect("D3", MISMATCH, "the engine serves /old"),
                DOWNLOADED.root("").args("/old --served-model-name=chat").expect("D4", MISMATCH, "started with model /old"),
                DOWNLOADED.fetcher(Container.NONE).expect("D5", UNVERIFIED, "downloader's command line cannot be read"),
                DOWNLOADED.fetcher(container("f", "--uri=s3://b/new --dir=/model"))
                        .expect("D5", UNVERIFIED, "downloader's command line cannot be read"),

                VLLM.reports(OTHER_COMMIT).expect("R1", MISMATCH, "the engine serves revision b"),
                VLLM.args(vllmLine("org/new", OTHER_COMMIT)).expect("R2", MISMATCH, "started with revision b"),
                VLLM.reports(COMMIT).args("org/new --served-model-name=chat").expect("R3", UNVERIFIED, "names no revision"),
                STUB.reports("abc").expect("R4", UNVERIFIED, "names revision abc"),
                STUB.args("--model chat --model-path stub://chat/r2 --revision=abc").expect("R4", UNVERIFIED, "names revision abc"),
                DOWNLOADED.reports(COMMIT).expect("R5", MATCH, ""),
                DOWNLOADED.reports(OTHER_COMMIT).expect("R6", UNVERIFIED, "names revision b"),

                VLLM.serving(container("engine:v0", vllmLine("org/new", COMMIT))).expect("P1", MISMATCH, "runs image engine:v0"),
                VLLM.args(vllmLine("org/new", COMMIT) + " --config=x").expect("P2", UNVERIFIED, "command line cannot be read"),
                VLLM.gone().expect("P3", UNVERIFIED, "gone or was replaced"),
                VLLM.serving(Container.NONE).expect("P4", UNVERIFIED, "not exactly one container"),
                VLLM.serving(new Container("engine:v1", "sha256:2", List.of(), VLLM.serving().arguments())).expect("P5", MATCH, ""));
    }

    @ParameterizedTest
    @MethodSource("cases")
    void eachRowIsDecidedAsTheDesignSays(Case c) {
        ServedCheck got = check(c);
        assertThat(got.verdict()).describedAs(got.reason()).isEqualTo(c.want());
        assertThat(got.reason()).contains(c.reason());
        // Whoever takes a replica out of the Service goes by this, so one nobody could judge must not look like a wrong one.
        assertThat(got.replicas()).extracting(ServedReplica::differs).containsOnly(c.want() == MISMATCH);
        if (c.want() == MATCH) {
            assertThat(got.reason()).isEmpty();
        }
    }

    /** A row without a case is a promise nobody checks, and a case without a row a rule nobody can read. */
    @Test
    void theDesignsTableAndTheseCasesAreTheSame() throws IOException {
        var stated = new TreeMap<String, String>();
        String text = Files.readString(DESIGNS.get(0)) + "\n" + Files.readString(DESIGNS.get(1));
        var m = Pattern.compile("(?m)^\\| ([A-Z]\\d+) \\|.*\\| (match|mismatch|`UNVERIFIED`) \\|$").matcher(text);
        while (m.find()) {
            assertThat(stated.put(m.group(1), m.group(2))).describedAs(m.group(1)).isNull();
        }
        var tested = new TreeMap<String, String>();
        cases().forEach(c -> tested.merge(c.row(), switch (c.want()) {
            case MATCHES -> "match";
            case MISMATCH -> "mismatch";
            case UNVERIFIED -> "`UNVERIFIED`";
        }, (a, b) -> a.equals(b) ? a : a + " and " + b));
        assertThat(tested).isEqualTo(stated);
        assertThat(new TreeSet<>(stated.values())).hasSize(3);
    }

    private static ServedCheck check(Case c) {
        RolloutStatus at = new RolloutStatus(7, 7, "Ready", 1, null, "uid");
        DeploymentState state = new DeploymentState("ns", "chat", "1", new ModelRelease("", c.uri(), c.triton() ? TRITON.serving().image() : "engine:v1", c.revision()),
                null, null, c.triton() ? DeploymentState.Engine.TRITON : c.engine() ? DeploymentState.Engine.VLLM : DeploymentState.Engine.NONE, c.manifest(), null, null, false, "chat", null, "", "", 0, "", "", "", new ArrayList<>(),
                false, at);
        ServedModels gateway = new ServedModels() {
            @Override
            public boolean configured() {
                return true;
            }

            @Override
            public Answer ask(TenantApiKey key, String deployment) {
                return new Answer("ns", "chat", "uid", 7, "chat", List.of(), "", List.of(new Replica("p", "pod-uid", false, c.answered(),
                        c.answered() ? "" : "model_not_listed", c.root(), c.reported())));
            }
        };
        ModelReleaseUseCase releases = only(ModelReleaseUseCase.class, "status", at);
        InferenceDeployments deployments = only(InferenceDeployments.class, "find", Optional.of(state));
        return new ServedRevisionService(releases, deployments, gateway,
                (ns, pod) -> c.podGone() ? Optional.empty() : Optional.of(new EnginePod("pod-uid", c.serving(), c.fetcher())))
                .check(null, "ns", "chat", at, TenantApiKey.of("key"));
    }

    private static <T> T only(Class<T> type, String method, Object answer) {
        return type.cast(Proxy.newProxyInstance(type.getClassLoader(), new Class<?>[] {type}, (p, m, a) -> {
            assertThat(m.getName()).isEqualTo(method);
            return answer;
        }));
    }
}
