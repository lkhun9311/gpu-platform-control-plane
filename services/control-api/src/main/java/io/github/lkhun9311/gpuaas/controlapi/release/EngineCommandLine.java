package io.github.lkhun9311.gpuaas.controlapi.release;

import java.util.HashMap;
import java.util.List;
import java.util.Map;
import java.util.Set;

/**
 * Says which model address, revision and served name a container was started with.
 *
 * <p>It reads a command line by the grammar of the engine the controller renders (internal/controller/inference_engine.go,
 * internal/engineargs, inferencedeployment_controller.go), because the same word means different things in each: --model is
 * the address for vLLM and the served name for the generic container.
 * Anything that grammar does not hold leaves the whole line unplaced, since a word nobody can read may change any of the
 * three: argparse takes a shortened flag, and vLLM reads flags from a file.
 */
final class EngineCommandLine {

    /** --host is in both, because the controller adds it to any engine it puts behind the mutual TLS proxy. */
    enum Grammar {
        /** The address first, or as --model, and flags after it. */
        VLLM("--model", "--served-model-name", true,
                Set.of("--model", "--served-model-name", "--revision", "--tokenizer-revision", "--port", "--host", "--dtype",
                        "--max-model-len", "--max-num-seqs", "--gpu-memory-utilization", "--max-num-batched-tokens",
                        "--scheduling-policy", "--long-prefill-token-threshold", "--shutdown-timeout"),
                Set.of("--enable-prefix-caching", "--no-enable-prefix-caching", "--async-scheduling", "--no-async-scheduling")),
        /** The container of a deployment without spec.engine; the controller renders no revision for it. */
        GENERIC("--model-path", "--model", false, Set.of("--model", "--model-path", "--revision", "--host"), Set.of());

        private final String address;
        private final String servedName;
        private final boolean addressFirst;
        private final Set<String> values;
        private final Set<String> switches;

        Grammar(String address, String servedName, boolean addressFirst, Set<String> values, Set<String> switches) {
            this.address = address;
            this.servedName = servedName;
            this.addressFirst = addressFirst;
            this.values = values;
            this.switches = switches;
        }
    }

    /**
     * @param revision empty when the line names none
     * @param unplaced why the line could not be read, and then the other fields are empty; empty when it could
     */
    record Started(String address, String revision, String servedName, String unplaced) {
    }

    /** What the model's downloader was started with; the fields and unplaced are as in {@link Started}. */
    record Fetched(String uri, String manifestSha256, String directory, String unplaced) {
    }

    private static final String POSITIONAL = "";

    private EngineCommandLine() {
    }

    static Started started(Grammar g, List<String> command, List<String> arguments) {
        Line line = read(command, arguments, g.addressFirst, g.values, g.switches);
        if (!line.unplaced.isEmpty()) {
            return new Started("", "", "", line.unplaced);
        }
        if (line.words.containsKey(POSITIONAL) && line.words.containsKey(g.address)) {
            return new Started("", "", "", "it names the model twice");
        }
        String address = line.words.getOrDefault(POSITIONAL, line.words.getOrDefault(g.address, ""));
        String servedName = line.words.getOrDefault(g.servedName, "");
        if (address.isEmpty() || servedName.isEmpty()) {
            return new Started("", "", "", "it names no " + (address.isEmpty() ? "model" : "served name"));
        }
        return new Started(address, line.words.getOrDefault("--revision", ""), servedName, "");
    }

    static Fetched fetched(List<String> command, List<String> arguments) {
        Set<String> flags = Set.of("--uri", "--manifest-sha256", "--dir");
        Line line = read(command, arguments, false, flags, Set.of());
        if (line.unplaced.isEmpty() && !line.words.keySet().equals(flags)) {
            line = Line.unplaced("it does not name an address, a manifest and a directory");
        }
        return new Fetched(line.words.getOrDefault("--uri", ""), line.words.getOrDefault("--manifest-sha256", ""),
                line.words.getOrDefault("--dir", ""), line.unplaced);
    }

    private record Line(Map<String, String> words, String unplaced) {
        static Line unplaced(String why) {
            return new Line(Map.of(), why);
        }
    }

    private static Line read(
            List<String> command, List<String> arguments, boolean positionalFirst, Set<String> values, Set<String> switches) {
        // The controller leaves the image's own entry point in place, so a command is somebody else's program.
        if (!command.isEmpty()) {
            return Line.unplaced("it runs a command of its own");
        }
        Map<String, String> words = new HashMap<>();
        for (int i = 0; i < arguments.size(); i++) {
            String word = arguments.get(i);
            // The kubelet replaces a reference before the engine sees it, and the Pod's object does not show by what.
            if (word.contains("$(")) {
                return Line.unplaced("it takes a word from the environment");
            }
            int equals = word.indexOf('=');
            String flag;
            String value;
            if (!word.startsWith("-")) {
                // Later on, a bare word may belong to the flag before it, as a second served name does.
                if (i > 0 || !positionalFirst) {
                    return Line.unplaced("it has a word with no flag");
                }
                flag = POSITIONAL;
                value = word;
            } else if (switches.contains(word)) {
                flag = word;
                value = "on";
            } else if (equals > 0 && values.contains(word.substring(0, equals))) {
                flag = word.substring(0, equals);
                value = word.substring(equals + 1);
            } else if (values.contains(word)) {
                flag = word;
                value = i + 1 < arguments.size() && !arguments.get(i + 1).startsWith("-") ? arguments.get(++i) : "";
                if (value.contains("$(")) {
                    return Line.unplaced("it takes a word from the environment");
                }
            } else {
                return Line.unplaced("it has a flag the platform does not render");
            }
            if (value.isEmpty()) {
                return Line.unplaced((flag.isEmpty() ? "the model" : flag) + " has no value");
            }
            if (words.put(flag, value) != null) {
                return Line.unplaced("it gives " + flag + " twice");
            }
        }
        return new Line(words, "");
    }
}
