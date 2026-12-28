package io.github.lkhun9311.gpuaas.controlapi.usage;

import io.github.lkhun9311.gpuaas.controlapi.config.ControlApiProperties;
import io.github.lkhun9311.gpuaas.controlapi.config.ControlApiProperties.Source;
import io.github.lkhun9311.gpuaas.controlapi.usage.port.ReplicaNames;
import io.github.lkhun9311.gpuaas.controlapi.usage.port.SourceRegistry;
import java.util.ArrayList;
import java.util.HashSet;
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
     * The Service's addresses say when that was not enough.
     */
    static final int NAMES_AHEAD = 4;
    /** How many names past the last replica found are asked for while the Service has an address nobody has named. */
    static final int NAMES_AT_MOST = 100;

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
        List<String> unnamed = new ArrayList<>();
        usage.sources().forEach(s -> found.put(s.name(), s));
        for (ControlApiProperties.ReplicatedSource group : usage.replicatedSources()) {
            if (!find(group, found)) {
                unnamed.add(group.name());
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
        // Reading the others would move their marks past rows that only the unnamed replica has.
        if (!unnamed.isEmpty()) {
            throw new IllegalStateException("the Service of " + unnamed + " has no address or a Pod that is none of its replicas found, "
                    + "so no usage is read and every invoice waits");
        }
        return List.copyOf(found.values());
    }

    /** Puts every replica of group that has an address into found; false unless the Service has addresses, all of them theirs. */
    private boolean find(ControlApiProperties.ReplicatedSource group, Map<String, Source> found) {
        Set<String> named = new HashSet<>();
        int last = group.replicas() - 1;
        int i = 0;
        for (; i <= last + NAMES_AHEAD; i++) {
            last = look(group.replica(i), i, last, named, found);
        }
        // Asked after the names, so a replica that starts in between is an address without a name and not the reverse.
        Set<String> all = replicas.addresses(group.service());
        for (; i <= last + NAMES_AT_MOST && !named.containsAll(all); i++) {
            last = look(group.replica(i), i, last, named, found);
        }
        // No address at all may be a lookup that failed for every name, and the replicas could be back by the time they are read.
        return !all.isEmpty() && named.containsAll(all);
    }

    private int look(Source s, int ordinal, int last, Set<String> named, Map<String, Source> found) {
        Set<String> at = replicas.addresses(s.url());
        if (at.isEmpty()) {
            return last;
        }
        named.addAll(at);
        found.putIfAbsent(s.name(), s);
        return Math.max(last, ordinal);
    }

    /** The source called name, when it is one that is read. */
    public Optional<Source> find(String name) {
        return usage.sources().stream().filter(s -> s.name().equals(name)).findFirst()
                .or(() -> unretired().contains(name) ? replica(name) : Optional.empty());
    }

    /** Whether a replica of this name has an address now; a source with a fixed address is never known to. */
    public boolean stillExists(String name) {
        return replica(name).filter(s -> !replicas.addresses(s.url()).isEmpty()).isPresent();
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
