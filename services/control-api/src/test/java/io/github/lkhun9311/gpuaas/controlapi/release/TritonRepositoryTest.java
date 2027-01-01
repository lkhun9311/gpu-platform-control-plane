package io.github.lkhun9311.gpuaas.controlapi.release;

import static org.assertj.core.api.Assertions.assertThat;

import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;
import io.github.lkhun9311.gpuaas.controlapi.release.EngineCommandLine.Started;
import io.github.lkhun9311.gpuaas.controlapi.release.port.EnginePods.Container;
import io.github.lkhun9311.gpuaas.controlapi.release.port.EnginePods.GivenFile;
import java.io.IOException;
import java.nio.file.Path;
import java.util.ArrayList;
import java.util.List;
import java.util.Map;
import java.util.TreeMap;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.params.ParameterizedTest;
import org.junit.jupiter.params.provider.CsvSource;

/** What a Triton container was started with, from the renderer's own Pod template with one thing changed at a time. */
class TritonRepositoryTest {

    private static final String REVISION = "a".repeat(40);
    private static final String MODEL_PATH = "/models/chat/1/model.json";
    private static final String CONFIG_PATH = "/models/chat/config.pbtxt";

    /** The container internal/controller renders, as the Pod reader hands it over. */
    static Container rendered() {
        try {
            JsonNode t = new ObjectMapper().readTree(Path.of("../../internal/controller/testdata/triton-pod-template.golden.json").toFile());
            JsonNode c = t.path("spec").path("containers").path(0);
            JsonNode notes = t.path("metadata").path("annotations");
            String prefix = "platform.lkhun9311.github.io/triton-";
            return new Container(c.path("image").asText(), "sha256:1", words(c.path("command")), words(c.path("args")),
                    Map.of(MODEL_PATH, new GivenFile(notes.path(prefix + "model.json").asText(), ""),
                            CONFIG_PATH, new GivenFile(notes.path(prefix + "config.pbtxt").asText(), "")),
                    c.path("volumeMounts").findValuesAsText("mountPath"));
        } catch (IOException e) {
            throw new IllegalStateException(e);
        }
    }

    private static List<String> words(JsonNode n) {
        List<String> out = new ArrayList<>();
        n.forEach(w -> out.add(w.asText()));
        return out;
    }

    static Container with(Container c, String path, GivenFile f) {
        Map<String, GivenFile> files = new TreeMap<>(c.files());
        files.put(path, f);
        return new Container(c.image(), c.imageId(), c.command(), c.arguments(), files, c.mounts());
    }

    static Container model(String from, String to) {
        Container c = rendered();
        String was = c.files().get(MODEL_PATH).content();
        assertThat(was).contains(from);
        return with(c, MODEL_PATH, new GivenFile(was.replace(from, to), ""));
    }

    static Container mounting(String... mounts) {
        Container c = rendered();
        List<String> all = new ArrayList<>(c.mounts());
        all.addAll(List.of(mounts));
        return new Container(c.image(), c.imageId(), c.command(), c.arguments(), c.files(), all);
    }

    static Container args(String from, String to) {
        Container c = rendered();
        String line = String.join(" ", c.arguments());
        assertThat(line).contains(from);
        return new Container(c.image(), c.imageId(), c.command(), List.of(line.replace(from, to).split(" ")), c.files(), c.mounts());
    }

    private static void assertUnplaced(Container c, String why) {
        Started s = TritonRepository.started(c);
        assertThat(s.unplaced()).contains(why);
        assertThat(s.address() + s.revision() + s.servedName()).isEmpty();
    }

    @Test
    void theRenderersOwnPodIsRead() {
        assertThat(TritonRepository.started(rendered())).isEqualTo(new Started("org/model", REVISION, "chat", ""));
        assertThat(TritonRepository.started(model(",\"dtype\":\"half\"", ""))).isEqualTo(new Started("org/model", REVISION, "chat", ""));
        assertThat(TritonRepository.started(model("\"revision\":\"" + REVISION + "\",", ""))).isEqualTo(new Started("org/model", "", "chat", ""));
    }

    @ParameterizedTest
    @CsvSource(delimiter = '|', quoteCharacter = '`', textBlock = """
            "dtype":"half"     | "load_format":"dummy"                | has the key "load_format"
            "dtype":"half"     | "Revision":"x"                       | has the key "Revision"
            "dtype":"half"     | "revision":"x"                       | each key once
            "dtype":"half"     | "dtype"                              | not one JSON object
            "model":"org/model" | "model":""                          | names no model
            "model":"org/model" | "model":7                           | names no model
            "model":"org/model" | "model":"org/other"                 | the tokenizer org/model and its engine the model org/other
            "revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" | "revision":null | is no text
            """)
    void aModelFileThatIsNotTheRenderersIsNotRead(String from, String to, String why) {
        assertUnplaced(model(from, to), why);
    }

    @Test
    void whatIsNoObjectIsNotRead() {
        for (String content : List.of("", "[]", "{} {}", "null")) {
            assertUnplaced(with(rendered(), MODEL_PATH, new GivenFile(content, "")), "not one JSON object");
        }
    }

    /** Triton serves the highest version it finds and every model there is, so nothing else may be in the repository. */
    @Test
    void aRepositoryThatHoldsMoreOrLessIsNotRead() {
        for (String more : List.of("/models/chat/2", "/models/other", "/models", "/", "/models/chat/1/lora.json")) {
            assertUnplaced(mounting(more), "also holds " + more);
        }
        assertUnplaced(mounting("/models/other/1/model.json"), "mounts 2 files");
        Container c = rendered();
        assertUnplaced(new Container(c.image(), "", c.command(), c.arguments(), c.files(), List.of("/dev/shm")), "mounts 0 files");
        assertUnplaced(new Container(c.image(), "", c.command(), c.arguments(), Map.of(), c.mounts()), "does not show what " + MODEL_PATH);
        assertThat(TritonRepository.started(mounting("/modelsets")).unplaced()).isEmpty();
    }

    @Test
    void aFileThatMayHaveChangedOrIsAnotherIsNotRead() {
        for (String path : List.of(MODEL_PATH, CONFIG_PATH)) {
            assertUnplaced(with(rendered(), path, new GivenFile(rendered().files().get(path).content(), "it was edited")), path + ": it was edited");
        }
        assertUnplaced(with(rendered(), CONFIG_PATH, new GivenFile("backend: \"python\"\n", "")), "config.pbtxt is not the one");
    }

    @Test
    void anotherCommandOrFlagIsNotRead() {
        Container c = rendered();
        assertUnplaced(new Container(c.image(), "", List.of(), c.arguments(), c.files(), c.mounts()), "command of its own");
        assertUnplaced(new Container(c.image(), "", c.command(), List.of(), c.files(), c.mounts()), "command of its own");
        assertUnplaced(args("openai_frontend/main.py", "openai_frontend/other.py"), "command of its own");
        assertUnplaced(args("--openai-port 8080", "--load-model other"), "does not render");
        assertUnplaced(args("--openai-port 8080", "--model-repository /other"), "--model-repository twice");
        assertUnplaced(args("--model-repository /models ", ""), "names no model repository");
        assertUnplaced(args("--tokenizer org/model", "--tokenizer org/other"), "the tokenizer org/other");
        assertUnplaced(args("--tokenizer org/model", "--tokenizer $(MODEL)"), "from the environment");
    }
}
