package io.github.lkhun9311.gpuaas.controlapi.release;

import com.fasterxml.jackson.core.JsonParser;
import com.fasterxml.jackson.core.JsonProcessingException;
import com.fasterxml.jackson.databind.DeserializationFeature;
import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;
import io.github.lkhun9311.gpuaas.controlapi.release.EngineCommandLine.Line;
import io.github.lkhun9311.gpuaas.controlapi.release.EngineCommandLine.Started;
import io.github.lkhun9311.gpuaas.controlapi.release.port.EnginePods.Container;
import io.github.lkhun9311.gpuaas.controlapi.release.port.EnginePods.GivenFile;
import java.util.Iterator;
import java.util.List;
import java.util.Set;
import java.util.TreeSet;
import java.util.regex.Pattern;
import java.util.stream.Collectors;

/**
 * Says which model address, revision and served name a Triton container was started with.
 *
 * <p>Triton's command line names only the directory of its model repository.
 * The address and the revision are in that repository's model.json, whose keys the vLLM backend passes to its engine, and
 * the served name is the name of the model's directory.
 * So what the Pod was given at those paths is read, in exactly the shape internal/controller/inference_triton.go renders.
 * Anything else leaves the container unplaced: another key may load other weights, and a second mount in the repository
 * may be a later version of the model, which Triton would serve in place of the first.
 * docs/superpowers/specs/2026-12-28-triton-served-revision-design.md has the reasons and the limits.
 */
final class TritonRepository {

    private static final String FRONTEND = "/opt/tritonserver/python/openai/openai_frontend/main.py";
    private static final Set<String> FLAGS = Set.of("--model-repository", "--tokenizer", "--openai-port", "--default-max-tokens");
    private static final String CONFIG = "backend: \"vllm\"\ninstance_group [{ count: 1, kind: KIND_MODEL }]\n";
    private static final Set<String> KEYS = Set.of("model", "revision", "dtype", "max_model_len", "max_num_seqs",
            "gpu_memory_utilization", "enable_prefix_caching", "max_num_batched_tokens", "async_scheduling", "generation_config");
    /** Python keeps the last of two equal keys, so a repeated one is refused and not resolved. */
    private static final ObjectMapper JSON = new ObjectMapper().enable(DeserializationFeature.FAIL_ON_TRAILING_TOKENS)
            .enable(JsonParser.Feature.STRICT_DUPLICATE_DETECTION);

    private TritonRepository() {
    }

    /** The unplaced reason names what cannot be read, unlike the one of {@link EngineCommandLine}, because it can be a file. */
    static Started started(Container c) {
        if (!c.command().equals(List.of("python3")) || c.arguments().isEmpty() || !c.arguments().getFirst().equals(FRONTEND)) {
            return unplaced("it runs a command of its own and not the platform's Triton frontend");
        }
        Line line = EngineCommandLine.read(List.of(), c.arguments().subList(1, c.arguments().size()), false, FLAGS, Set.of());
        if (!line.unplaced().isEmpty()) {
            return unplaced("its command line cannot be read: " + line.unplaced());
        }
        String repository = line.words().getOrDefault("--model-repository", "");
        if (!repository.startsWith("/") || repository.endsWith("/")) {
            return unplaced("its command line names no model repository");
        }
        // A mount above the repository puts other files into it, so it counts as one inside.
        Set<String> inside = c.mounts().stream()
                .filter(m -> m.equals(repository) || m.startsWith(repository + "/") || repository.startsWith(m.endsWith("/") ? m : m + "/"))
                .collect(Collectors.toCollection(TreeSet::new));
        var models = inside.stream().map(Pattern.compile(Pattern.quote(repository) + "/([^/]+)/1/model\\.json")::matcher)
                .filter(m -> m.matches()).toList();
        if (models.size() != 1) {
            return unplaced("its Pod mounts " + models.size() + " files " + repository + "/<name>/1/model.json, and a Triton engine reads one");
        }
        String name = models.getFirst().group(1);
        String modelPath = models.getFirst().group();
        String configPath = repository + "/" + name + "/config.pbtxt";
        inside.removeAll(Set.of(modelPath, configPath));
        if (!inside.isEmpty()) {
            return unplaced("its model repository also holds " + String.join(", ", inside) + ", which the platform does not render");
        }
        for (String path : List.of(modelPath, configPath)) {
            GivenFile f = c.files().get(path);
            if (f == null) {
                return unplaced("its Pod does not show what " + path + " holds");
            }
            if (!f.doubt().isEmpty()) {
                return unplaced("its Pod does not show what the engine read at " + path + ": " + f.doubt());
            }
        }
        if (!c.files().get(configPath).content().equals(CONFIG)) {
            return unplaced("its config.pbtxt is not the one the platform renders");
        }
        return model(c.files().get(modelPath).content(), name, line.words().getOrDefault("--tokenizer", ""));
    }

    private static Started model(String content, String name, String tokenizer) {
        JsonNode model;
        try {
            model = JSON.readTree(content);
        } catch (JsonProcessingException e) {
            return unplaced("its model.json is not one JSON object with each key once");
        }
        if (!model.isObject()) {
            return unplaced("its model.json is not one JSON object with each key once");
        }
        for (Iterator<String> keys = model.fieldNames(); keys.hasNext();) {
            String key = keys.next();
            if (!KEYS.contains(key)) {
                return unplaced("its model.json has the key \"" + key + "\", which the platform does not render");
            }
        }
        String address = model.path("model").asText("");
        if (address.isEmpty() || !model.path("model").isTextual()) {
            return unplaced("its model.json names no model");
        }
        if (model.has("revision") && !model.get("revision").isTextual()) {
            return unplaced("its model.json gives a revision that is no text");
        }
        // The frontend applies the chat template of the repository it is given, so another one answers as another model.
        if (!tokenizer.equals(address)) {
            return unplaced("its frontend was given the tokenizer " + tokenizer + " and its engine the model " + address);
        }
        return new Started(address, model.path("revision").asText(""), name, "");
    }

    private static Started unplaced(String why) {
        return new Started("", "", "", why);
    }
}
