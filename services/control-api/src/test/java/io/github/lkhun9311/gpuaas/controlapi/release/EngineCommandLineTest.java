package io.github.lkhun9311.gpuaas.controlapi.release;

import static org.assertj.core.api.Assertions.assertThat;

import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;
import io.github.lkhun9311.gpuaas.controlapi.release.EngineCommandLine.Fetched;
import io.github.lkhun9311.gpuaas.controlapi.release.EngineCommandLine.Grammar;
import io.github.lkhun9311.gpuaas.controlapi.release.EngineCommandLine.Started;
import java.io.IOException;
import java.nio.file.Files;
import java.nio.file.Path;
import java.util.ArrayList;
import java.util.List;
import java.util.TreeSet;
import java.util.regex.Pattern;
import java.util.stream.Stream;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.params.ParameterizedTest;
import org.junit.jupiter.params.provider.CsvSource;

/** Every form a command line can take, and the renderer's own output, so a flag added there and not here fails. */
class EngineCommandLineTest {

    private static final Path REPO = Path.of("../..");

    private static List<String> words(String line) {
        return line == null ? List.of() : List.of(line.split(" "));
    }

    @ParameterizedTest
    @CsvSource(delimiter = '|', textBlock = """
            VLLM    | org/m --served-model-name=chat --revision=abc                            | org/m     | abc | chat
            VLLM    | org/m --served-model-name chat --revision abc                            | org/m     | abc | chat
            VLLM    | --model org/m --served-model-name=chat                                   | org/m     | ''  | chat
            VLLM    | --served-model-name=chat --model=org/m --revision=abc                    | org/m     | abc | chat
            VLLM    | org/m --no-async-scheduling --served-model-name chat --tokenizer-revision=zzz | org/m | ''  | chat
            VLLM    | org/old --served-model-name=org/new --revision=abc                       | org/old   | abc | org/new
            GENERIC | --model chat --model-path stub://chat/r1?tokens=8                        | stub://chat/r1?tokens=8 | '' | chat
            GENERIC | --model=chat --model-path=stub://chat/r1?tokens=8 --revision=abc         | stub://chat/r1?tokens=8 | abc | chat
            GENERIC | --model org/new --model-path org/old                                     | org/old   | ''  | org/new
            VLLM    | org/m --served-model-name=chat --revision=abc --host=127.0.0.1           | org/m     | abc | chat
            GENERIC | --model chat --model-path stub://chat/r1 --host=127.0.0.1                | stub://chat/r1 | '' | chat
            """)
    void eachFieldIsReadFromItsOwnPlace(Grammar g, String line, String address, String revision, String servedName) {
        assertThat(EngineCommandLine.started(g, List.of(), words(line))).isEqualTo(new Started(address, revision, servedName, ""));
    }

    @ParameterizedTest
    @CsvSource(delimiter = '|', textBlock = """
            VLLM    | --served-model-name=chat --revision=abc                    | names no model
            VLLM    | org/m --revision=abc                                       | names no served name
            VLLM    | org/m --model=org/m --served-model-name=chat               | names the model twice
            VLLM    | org/m --served-model-name=chat --revision=a --revision=a   | --revision twice
            VLLM    | org/m --served-model-name=chat --served-model-name=chat    | --served-model-name twice
            VLLM    | --served-model-name chat org/new --model=org/old           | word with no flag
            VLLM    | org/m org/n --served-model-name=chat                       | word with no flag
            VLLM    | org/m --served-model-name=chat --rev=abc                   | does not render
            VLLM    | org/m --served_model_name=chat                             | does not render
            VLLM    | org/m --served-model-name=chat --config=x.yaml             | does not render
            VLLM    | org/m --served-model-name=chat --no-async-scheduling=x     | does not render
            VLLM    | org/m --served-model-name=chat -r abc                      | does not render
            VLLM    | org/m --served-model-name=chat --revision                  | --revision has no value
            VLLM    | org/m --served-model-name=chat --revision=                 | --revision has no value
            VLLM    | org/m --revision --served-model-name=chat                  | --revision has no value
            VLLM    | $(MODEL) --served-model-name=chat                          | from the environment
            VLLM    | org/m --served-model-name $(NAME)                          | from the environment
            VLLM    |                                                            | names no model
            GENERIC | org/m --model chat --model-path org/m                      | word with no flag
            GENERIC | --model chat                                               | names no model
            GENERIC | --model-path org/m                                         | names no served name
            GENERIC | --model chat --model-path org/m --served-model-name=chat   | does not render
            GENERIC | --model chat --model-path org/m --model-path org/n         | --model-path twice
            """)
    void whatTheGrammarCannotPlaceIsSaidAndNothingIsRead(Grammar g, String line, String why) {
        Started s = EngineCommandLine.started(g, List.of(), words(line));
        assertThat(s.unplaced()).contains(why);
        assertThat(s.address() + s.revision() + s.servedName()).isEmpty();
    }

    @Test
    void aCommandOfItsOwnIsNotOneThePlatformRenders() {
        List<String> line = words("org/m --served-model-name=chat");
        assertThat(EngineCommandLine.started(Grammar.VLLM, List.of("sh", "-c"), line).unplaced()).contains("command of its own");
        assertThat(EngineCommandLine.fetched(List.of("sh"), words("--uri=u --manifest-sha256=d --dir=/m")).unplaced())
                .contains("command of its own");
    }

    @Test
    void theDownloaderIsReadTheSameWay() {
        assertThat(EngineCommandLine.fetched(List.of(), words("--uri=s3://b/m --manifest-sha256=d --dir=/model")))
                .isEqualTo(new Fetched("s3://b/m", "d", "/model", ""));
        for (String bad : List.of("--uri=s3://b/m --dir=/model", "--uri=u --uri=v --manifest-sha256=d --dir=/m",
                "--uri=u --manifest-sha256=d --dir=/m x", "-uri=u --manifest-sha256=d --dir=/m")) {
            assertThat(EngineCommandLine.fetched(List.of(), words(bad)).unplaced()).describedAs(bad).isNotEmpty();
        }
    }

    /** The goldens are what the controller renders, vLLM's and the generic container's. */
    @Test
    void theRenderersOwnLinesAreRead() throws IOException {
        List<Started> read = new ArrayList<>();
        try (Stream<Path> files = Files.list(REPO.resolve("internal/controller/testdata"))) {
            for (Path f : files.filter(p -> p.getFileName().toString().startsWith("inference-")).sorted().toList()) {
                for (JsonNode c : new ObjectMapper().readTree(f.toFile()).findValues("containers")) {
                    List<String> args = new ArrayList<>();
                    c.path(0).path("args").forEach(a -> args.add(a.asText()));
                    Grammar g = args.contains("--model-path") ? Grammar.GENERIC : Grammar.VLLM;
                    Started s = EngineCommandLine.started(g, List.of(), args);
                    assertThat(s.unplaced()).describedAs(f + " " + args).isEmpty();
                    read.add(s);
                }
            }
        }
        assertThat(read).anyMatch(s -> !s.revision().isEmpty()).anyMatch(s -> s.revision().isEmpty());
    }

    /** Profiles without a golden are covered by the flags in the renderer's source. */
    @Test
    void everyFlagTheRendererWritesIsKnown() throws IOException {
        TreeSet<String> flags = new TreeSet<>();
        for (String f : List.of("internal/controller/inference_engine.go", "internal/engineargs/engineargs.go")) {
            var m = Pattern.compile("\"(--[a-z-]+)(=?)").matcher(Files.readString(REPO.resolve(f)));
            while (m.find()) {
                flags.add(m.group(1) + (m.group(2).isEmpty() ? "" : "=x"));
            }
        }
        // The mutual TLS proxy's flags are in the same file, so only what is added to the engine's own line is taken from it.
        var added = Pattern.compile("engineLoopbackArg = \"(--[a-z-]+=)")
                .matcher(Files.readString(REPO.resolve("internal/controller/inference_engine_tls.go")));
        assertThat(added.find()).isTrue();
        flags.add(added.group(1) + "x");
        assertThat(flags).contains("--revision=x", "--no-async-scheduling", "--long-prefill-token-threshold=x");
        for (String flag : flags) {
            assertThat(EngineCommandLine.started(Grammar.VLLM, List.of(), List.of("org/m", flag)).unplaced())
                    .describedAs(flag).doesNotContain("does not render");
        }
    }
}
