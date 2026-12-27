package io.github.lkhun9311.gpuaas.controlapi.usage;

import io.github.lkhun9311.gpuaas.controlapi.config.ControlApiProperties;
import io.github.lkhun9311.gpuaas.controlapi.config.ControlApiProperties.Source;
import io.github.lkhun9311.gpuaas.controlapi.usage.port.ReplicaNames;
import io.github.lkhun9311.gpuaas.controlapi.usage.port.SourceRegistry;
import java.util.ArrayList;
import java.util.LinkedHashMap;
import java.util.LinkedHashSet;
import java.util.List;
import java.util.Map;
import java.util.Optional;
import java.util.Set;
import java.util.stream.Collectors;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;
import org.springframework.stereotype.Component;

/**
 * Which gateway ledgers are read, and which hold an invoice back.
 *
 * <p>The configuration states how many replicas there are, and the cluster can run more or fewer than that.
 * A replica above the count is read as soon as it has a name, because an invoice closed without it would miss its rows
 * and nothing would say so.
 * A replica that was removed holds every window after its last read until an administrator retires it.
 */
@Component
public class UsageSources {

    private static final Logger log = LoggerFactory.getLogger(UsageSources.class);

    /**
     * How many names past the last replica found are asked for.
     * It is more than one because a replica that waits for a node has no name yet while one above it may be serving.
     */
    static final int NAMES_AHEAD = 4;

    private final ControlApiProperties.Usage usage;
    private final SourceRegistry registry;
    private final ReplicaNames replicas;
    /** What the log already says, so that each source is reported once per change and not on every pass. */
    private Set<String> reported = Set.of();

    public UsageSources(ControlApiProperties props, SourceRegistry registry, ReplicaNames replicas) {
        this.usage = props.usage();
        this.registry = registry;
        this.replicas = replicas;
    }

    public boolean isConfigured(String name) {
        return usage.sourceNames().contains(name);
    }

    /** The sources that must all have been read past a window's end before it is complete. */
    public List<String> holding() {
        Set<String> names = new LinkedHashSet<>(usage.sourceNames());
        // With nothing configured nothing is read, and no source left over from before can vouch for a window.
        if (!names.isEmpty()) {
            names.addAll(unretired());
        }
        return List.copyOf(names);
    }

    /** The sources whose gaps count: a retired one no longer has to vouch, and the rows it lost stay lost. */
    public List<String> known() {
        Set<String> names = new LinkedHashSet<>(usage.sourceNames());
        registry.all().forEach(e -> names.add(e.source()));
        return List.copyOf(names);
    }

    /** What one pass reads, with every replica found recorded before any is read. */
    public synchronized List<Source> toPull() {
        Map<String, Source> found = new LinkedHashMap<>();
        usage.sources().forEach(s -> found.put(s.name(), s));
        for (ControlApiProperties.ReplicatedSource group : usage.replicatedSources()) {
            int last = group.replicas() - 1;
            for (int i = group.replicas(); i <= last + NAMES_AHEAD; i++) {
                Source s = group.replica(i);
                if (!found.containsKey(s.name()) && replicas.exists(s.url())) {
                    found.put(s.name(), s);
                    last = i;
                }
            }
        }
        // All of them first: a pass that moved the other replicas' marks before it recorded a new one would vouch for a
        // window that the new one may have rows in.
        found.keySet().forEach(registry::meet);
        List<String> left = unretired();
        for (String name : left) {
            if (!found.containsKey(name)) {
                replica(name).ifPresent(s -> found.put(name, s));
            }
        }
        report(left);
        return List.copyOf(found.values());
    }

    /** The source called name, when it is one that is read. */
    public Optional<Source> find(String name) {
        return usage.sources().stream().filter(s -> s.name().equals(name)).findFirst()
                .or(() -> unretired().contains(name) ? replica(name) : Optional.empty());
    }

    /** Whether a replica of this name has an address now; a source with a fixed address is never known to. */
    public boolean stillExists(String name) {
        return replica(name).filter(s -> replicas.exists(s.url())).isPresent();
    }

    private List<String> unretired() {
        return registry.all().stream().filter(e -> e.stoppedAt() == null).map(SourceRegistry.Entry::source).toList();
    }

    private Optional<Source> replica(String name) {
        return usage.replicatedSources().stream().flatMap(g -> g.replicaNamed(name).stream()).findFirst();
    }

    private void report(List<String> unretired) {
        List<String> extra = new ArrayList<>(unretired);
        extra.removeAll(usage.sourceNames());
        for (String name : extra) {
            if (!reported.contains(name)) {
                log.warn("usage source {} is not in the configuration and holds every invoice until it is read past the "
                        + "window's end or retired", name);
            }
        }
        reported = extra.stream().collect(Collectors.toUnmodifiableSet());
    }
}
