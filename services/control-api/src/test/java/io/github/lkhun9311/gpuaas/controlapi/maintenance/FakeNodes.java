package io.github.lkhun9311.gpuaas.controlapi.maintenance;

import io.github.lkhun9311.gpuaas.controlapi.maintenance.port.Nodes;
import java.util.ArrayList;
import java.util.HashMap;
import java.util.List;
import java.util.Map;
import java.util.Optional;
import java.util.TreeMap;
import java.util.UUID;

/**
 * A cluster in memory that keeps the two promises the reconciler rests on: a write of a node that changed since it was
 * read is refused, and an eviction names one Pod by uid.
 */
class FakeNodes implements Nodes {

    /** Called before and after each write, so that a test can stop the service or run another replica right there. */
    interface Hook {
        void at(String call);
    }

    private record State(
            String uid, long version, boolean ready, long capacity, long allocatable, String taint, boolean weak, List<String> faults) {}

    final Map<String, State> nodes = new TreeMap<>();
    final Map<String, List<Pod>> pods = new HashMap<>();
    final List<String> held = new ArrayList<>();
    final List<Pod> evicted = new ArrayList<>();
    int writes;
    Hook hook = call -> {};

    void add(String name, long gpus) {
        nodes.put(name, new State(UUID.randomUUID().toString(), 1, true, gpus, gpus, null, false, List.of()));
        pods.put(name, new ArrayList<>());
    }

    void health(String name, boolean ready, long allocatable, String... faults) {
        State s = nodes.get(name);
        nodes.put(name, new State(s.uid, s.version + 1, ready, s.capacity, allocatable, s.taint, s.weak, List.of(faults)));
    }

    void taint(String name, String value) {
        State s = nodes.get(name);
        nodes.put(name, new State(s.uid, s.version + 1, s.ready, s.capacity, s.allocatable, value, false, s.faults));
        writes++;
    }

    /** Somebody makes the taint one that only asks the scheduler to prefer another node. */
    void weaken(String name) {
        State s = nodes.get(name);
        nodes.put(name, new State(s.uid, s.version + 1, s.ready, s.capacity, s.allocatable, s.taint, true, s.faults));
    }

    String taint(String name) {
        return nodes.get(name).taint;
    }

    Pod pod(String node, String name, boolean stays, boolean controlled) {
        Pod p = new Pod("team-a", name, UUID.randomUUID().toString(), stays, controlled, false);
        pods.get(node).add(p);
        return p;
    }

    @Override
    public List<Node> list() {
        return nodes.keySet().stream().map(n -> find(n).orElseThrow()).toList();
    }

    @Override
    public Optional<Node> find(String name) {
        return Optional.ofNullable(nodes.get(name)).map(s -> new Node(name, s.uid, "" + s.version, s.ready, false, s.capacity,
                s.allocatable, s.taint, s.taint != null && !s.weak, s.faults));
    }

    private boolean write(Node seen, String call, String value) {
        hook.at("before " + call);
        State s = nodes.get(seen.name());
        boolean same = s != null && s.uid.equals(seen.uid()) && ("" + s.version).equals(seen.version());
        if (same) {
            taint(seen.name(), value);
        }
        hook.at("after " + call);
        return same;
    }

    @Override
    public boolean block(Node seen, UUID maintenance) {
        return write(seen, "block", maintenance.toString());
    }

    @Override
    public boolean unblock(Node seen, UUID maintenance) {
        return !seen.marks(maintenance) || write(seen, "unblock", null);
    }

    @Override
    public List<Pod> podsOn(String node) {
        hook.at("before pods");
        return List.copyOf(pods.getOrDefault(node, List.of()));
    }

    @Override
    public Eviction evict(Pod pod) {
        hook.at("before evict");
        Eviction result = Eviction.ACCEPTED;
        if (held.contains(pod.name())) {
            result = Eviction.HELD;
        } else if (pods.values().stream().anyMatch(on -> on.removeIf(p -> p.uid().equals(pod.uid())))) {
            evicted.add(pod);
        }
        hook.at("after evict");
        return result;
    }
}
