package io.github.lkhun9311.gpuaas.controlapi.maintenance;

import static org.assertj.core.api.Assertions.assertThat;
import static org.assertj.core.api.Assertions.assertThatThrownBy;

import io.github.lkhun9311.gpuaas.controlapi.PostgresTest;
import io.github.lkhun9311.gpuaas.controlapi.config.Role;
import io.github.lkhun9311.gpuaas.controlapi.error.NotFoundException;
import io.github.lkhun9311.gpuaas.controlapi.maintenance.port.MaintenanceStore;
import io.github.lkhun9311.gpuaas.controlapi.maintenance.port.MaintenanceStore.Request;
import io.github.lkhun9311.gpuaas.controlapi.maintenance.port.MaintenanceStore.Step;
import io.github.lkhun9311.gpuaas.controlapi.release.ClusterUnavailableException;
import io.github.lkhun9311.gpuaas.controlapi.security.Caller;
import java.time.Duration;
import java.util.ArrayList;
import java.util.List;
import java.util.Random;
import java.util.UUID;
import java.util.concurrent.Callable;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.jdbc.core.simple.JdbcClient;

/**
 * Node maintenance from the request to the return, on a real database and a cluster in memory.
 * The numbers are the requirements of docs/superpowers/specs/2027-01-02-node-maintenance-design.md.
 *
 * <p>Mutations that turn this red: move without the version; lift a taint without looking at its value; take
 * {@code sweep} out; write the return and lift the taint in the other order; let {@code checked} keep its start after a
 * failed check or a pause.
 */
class MaintenanceReconcilerTest extends PostgresTest {

    private static final Caller ROOT = new Caller("root", null, Role.ADMIN, null);
    private static final Duration SETTLE = Duration.ofSeconds(60);

    /** The process dies here; an Error, so that no handler of the code under test takes it for a failed call. */
    private static final class Died extends Error {}

    @Autowired MaintenanceStore store;
    @Autowired JdbcClient jdbc;

    private final FakeNodes cluster = new FakeNodes();
    private MaintenanceProperties props;
    private NodeMaintenanceService service;
    private MaintenanceReconciler loop;

    @BeforeEach
    void start() {
        // The steps are append-only, so the tests close what an earlier one left and never delete it.
        jdbc.sql("UPDATE node_maintenances SET phase = 'ABANDONED', checks_since = NULL WHERE phase NOT IN ('RETURNED', 'CANCELLED', 'ABANDONED')").update();
        limit(1);
        cluster.add("gpu-1", 4);
        cluster.add("gpu-2", 4);
        cluster.add("gpu-3", 4);
    }

    private void limit(int nodesOut) {
        props = new MaintenanceProperties(true, nodesOut, Duration.ofSeconds(5), SETTLE);
        service = new NodeMaintenanceService(cluster, store, props);
        loop = new MaintenanceReconciler(cluster, store, props);
    }

    private Maintenance request(String node) {
        return service.request(ROOT, new Request(UUID.randomUUID().toString(), node, "driver update", null));
    }

    private Maintenance now(Maintenance m) {
        return store.find(m.id()).orElseThrow();
    }

    private void passes(int n) {
        for (int i = 0; i < n; i++) {
            loop.reconcile();
        }
    }

    /** Lets the time pass that the checks have held, and the look before this one stay recent. */
    private void settleTimePasses(Maintenance m) {
        jdbc.sql("UPDATE node_maintenances SET checks_since = checks_since - interval '61 seconds' WHERE id = ?").param(m.id()).update();
    }

    private Maintenance inMaintenance(String node) {
        Maintenance m = request(node);
        passes(3);
        assertThat(now(m).phase()).isEqualTo(Phase.IN_MAINTENANCE);
        return m;
    }

    private List<Phase> steps(Maintenance m) {
        return store.steps(m.id()).stream().map(Step::phase).toList();
    }

    @Test
    void aNodeGoesOutAndComesBack() {
        cluster.pod("gpu-1", "engine", false, true);
        var daemon = cluster.pod("gpu-1", "exporter", true, true);
        Maintenance m = request("gpu-1");
        assertThat(m.phase()).isEqualTo(Phase.REQUESTED);
        assertThat(m.expectedGpus()).isEqualTo(4);
        passes(3);
        assertThat(now(m).phase()).isEqualTo(Phase.IN_MAINTENANCE);
        assertThat(cluster.taint("gpu-1")).isEqualTo(m.id().toString());
        assertThat(cluster.podsOn("gpu-1")).as("R7").containsExactly(daemon);

        service.complete(ROOT, m.id());
        passes(1);
        assertThat(now(m).phase()).isEqualTo(Phase.VERIFYING);
        settleTimePasses(m);
        passes(2);
        assertThat(now(m).phase()).isEqualTo(Phase.RETURNED);
        assertThat(cluster.taint("gpu-1")).isNull();
        assertThat(steps(m)).containsExactly(Phase.REQUESTED, Phase.BLOCKING, Phase.DRAINING, Phase.IN_MAINTENANCE,
                Phase.VERIFYING, Phase.RETURNING, Phase.RETURNED);
    }

    @Test
    void r1AndR2AKeyStandsForOneRequest() {
        Request r = new Request(UUID.randomUUID().toString(), "gpu-1", "driver update", null);
        Maintenance m = service.request(ROOT, r);
        assertThat(service.request(ROOT, r).id()).isEqualTo(m.id());
        for (Request other : List.of(new Request(r.key(), "gpu-2", r.reason(), null), new Request(r.key(), "gpu-1", "memory", null),
                new Request(r.key(), "gpu-1", r.reason(), 4L))) {
            assertThatThrownBy(() -> service.request(ROOT, other)).isInstanceOf(MaintenanceConflictException.class)
                    .hasMessageContaining("another request");
        }
        cluster.nodes.remove("gpu-1");
        assertThat(service.request(ROOT, r).id()).as("the answer does not need the node").isEqualTo(m.id());
    }

    @Test
    void r3OneOpenMaintenancePerNode() {
        Maintenance m = request("gpu-1");
        assertThatThrownBy(() -> request("gpu-1")).isInstanceOf(MaintenanceConflictException.class)
                .hasMessageContaining(m.id().toString());
        assertThatThrownBy(() -> request("no-such-node")).isInstanceOf(NotFoundException.class);
    }

    @Test
    void aNodeWithoutGpusNeedsTheNumber() {
        cluster.add("lost", 0);
        assertThatThrownBy(() -> request("lost")).isInstanceOf(MaintenanceConflictException.class);
        assertThat(service.request(ROOT, new Request(UUID.randomUUID().toString(), "lost", "memory", 8L)).expectedGpus()).isEqualTo(8);
    }

    @Test
    void r4AndR14RequestsAndReplicasTogetherKeepTheLimit() throws Exception {
        limit(2);
        for (int i = 4; i <= 12; i++) {
            cluster.add("gpu-" + i, 4);
        }
        try (ExecutorService pool = Executors.newFixedThreadPool(8)) {
            List<Callable<Object>> calls = new ArrayList<>();
            for (int i = 1; i <= 12; i++) {
                String node = "gpu-" + i;
                calls.add(() -> request(node));
                calls.add(() -> {
                    store.admit(2);
                    return null;
                });
            }
            for (var f : pool.invokeAll(calls)) {
                f.get();
            }
        }
        store.admit(2);
        assertThat(store.open()).hasSize(12);
        List<Maintenance> out = store.open().stream().filter(m -> m.phase() != Phase.REQUESTED).toList();
        assertThat(out).hasSize(2);
        for (Maintenance m : out) {
            assertThat(steps(m)).containsExactly(Phase.REQUESTED, Phase.BLOCKING);
        }
    }

    @Test
    void r4TheLimitCanChangeWhileNodesAreOut() {
        List<Maintenance> all = List.of(request("gpu-1"), request("gpu-2"), request("gpu-3"));
        passes(1);
        assertThat(all).extracting(m -> now(m).phase() == Phase.REQUESTED).containsExactly(false, true, true);
        limit(2);
        passes(1);
        assertThat(all).extracting(m -> now(m).phase() == Phase.REQUESTED).as("one more and not two").containsExactly(false, false, true);
        limit(1);
        passes(3);
        assertThat(all).extracting(m -> now(m).phase()).as("what is out goes on")
                .containsExactly(Phase.IN_MAINTENANCE, Phase.IN_MAINTENANCE, Phase.REQUESTED);
    }

    @Test
    void r8AndR9WhatHoldsTheDrainIsNamedAndTheOthersLeave() {
        cluster.held.add("held");
        cluster.pod("gpu-1", "held", false, true);
        var bare = cluster.pod("gpu-1", "bare", false, false);
        cluster.pod("gpu-1", "free", false, true);
        Maintenance m = request("gpu-1");
        passes(4);
        assertThat(cluster.podsOn("gpu-1")).extracting("name").containsExactly("held", "bare");
        assertThat(now(m).phase()).isEqualTo(Phase.DRAINING);
        assertThat(now(m).blockedBy()).isEqualTo(
                "team-a/held is held by a disruption budget, team-a/bare has no controller that would create it again");
        cluster.held.clear();
        cluster.pods.get("gpu-1").remove(bare);
        passes(2);
        assertThat(now(m).phase()).isEqualTo(Phase.IN_MAINTENANCE);
        assertThat(now(m).blockedBy()).isEmpty();
    }

    @Test
    void r10TheTaintComesBackAndLateArrivalsLeave() {
        Maintenance m = inMaintenance("gpu-1");
        cluster.taint("gpu-1", null);
        cluster.pod("gpu-1", "late", false, true);
        passes(2);
        assertThat(cluster.taint("gpu-1")).isEqualTo(m.id().toString());
        assertThat(cluster.podsOn("gpu-1")).isEmpty();
        assertThat(now(m).phase()).isEqualTo(Phase.IN_MAINTENANCE);
    }

    @Test
    void r11AFailedCheckKeepsTheNodeOutAndStartsTheTimeAgain() {
        Maintenance m = inMaintenance("gpu-1");
        service.complete(ROOT, m.id());
        cluster.health("gpu-1", false, 4);
        passes(1);
        assertThat(now(m).blockedBy()).isEqualTo("the node is not Ready");
        cluster.health("gpu-1", true, 3);
        passes(1);
        assertThat(now(m).blockedBy()).isEqualTo("the node offers 3 of 4 GPUs");
        cluster.health("gpu-1", true, 4, "gpu-fault");
        passes(1);
        assertThat(now(m).blockedBy()).isEqualTo("the node has the fault taint gpu-fault");

        cluster.health("gpu-1", true, 4);
        passes(1);
        assertThat(now(m).blockedBy()).isEmpty();
        settleTimePasses(m);
        cluster.health("gpu-1", true, 3);
        passes(1);
        cluster.health("gpu-1", true, 4);
        passes(2);
        assertThat(now(m).phase()).as("one failed look starts the time again").isEqualTo(Phase.VERIFYING);
        assertThat(cluster.taint("gpu-1")).isEqualTo(m.id().toString());
    }

    @Test
    void r11AFailureThatAnotherReplicaSawStopsTheReturn() {
        Maintenance m = inMaintenance("gpu-1");
        service.complete(ROOT, m.id());
        passes(1);
        settleTimePasses(m);
        Maintenance read = now(m);
        assertThat(store.checked(read, true, "", SETTLE)).as("this replica saw the time reached").isTrue();
        store.checked(read, false, "the node is not Ready", SETTLE);
        assertThat(store.move(read, Phase.RETURNING, "")).isFalse();
        assertThat(now(m).phase()).isEqualTo(Phase.VERIFYING);
        assertThat(now(m).checksSince()).isNull();
    }

    @Test
    void r11AGapThatAnotherReplicaSawStopsTheReturn() {
        Maintenance m = inMaintenance("gpu-1");
        service.complete(ROOT, m.id());
        passes(1);
        settleTimePasses(m);
        Maintenance read = now(m);
        assertThat(store.checked(read, true, "", SETTLE)).as("this replica saw the time reached").isTrue();
        jdbc.sql("UPDATE node_maintenances SET checks_at = checks_at - interval '31 seconds' WHERE id = ?").param(m.id()).update();
        assertThat(store.checked(read, true, "", SETTLE)).as("the other one came after a gap").isFalse();
        assertThat(store.move(read, Phase.RETURNING, "")).isFalse();
    }

    @Test
    void r11TimeWithoutTheTaintDoesNotCount() {
        Maintenance m = inMaintenance("gpu-1");
        service.complete(ROOT, m.id());
        passes(1);
        settleTimePasses(m);
        cluster.taint("gpu-1", null);
        passes(1);
        assertThat(cluster.taint("gpu-1")).isEqualTo(m.id().toString());
        assertThat(now(m).blockedBy()).isEqualTo("the node had lost the maintenance's taint");
        assertThat(now(m).checksSince()).isNull();
        passes(1);
        assertThat(now(m).phase()).isEqualTo(Phase.VERIFYING);
        settleTimePasses(m);
        passes(2);
        assertThat(now(m).phase()).isEqualTo(Phase.RETURNED);
    }

    @Test
    void r10AWeakenedTaintIsMadeWholeAndItsTimeDoesNotCount() {
        Maintenance m = inMaintenance("gpu-1");
        cluster.weaken("gpu-1");
        passes(1);
        assertThat(cluster.find("gpu-1").orElseThrow().blockedFor(m.id())).isTrue();
        service.complete(ROOT, m.id());
        passes(1);
        settleTimePasses(m);
        cluster.weaken("gpu-1");
        passes(2);
        assertThat(now(m).phase()).isEqualTo(Phase.VERIFYING);
        assertThat(cluster.find("gpu-1").orElseThrow().blockedFor(m.id())).isTrue();
        settleTimePasses(m);
        passes(1);
        assertThat(now(m).phase()).isEqualTo(Phase.RETURNING);
        cluster.weaken("gpu-1");
        List<Phase> lifted = new ArrayList<>();
        cluster.hook = call -> {
            if (call.equals("before unblock")) {
                lifted.add(now(m).phase());
            }
        };
        passes(1);
        assertThat(now(m).phase()).isEqualTo(Phase.RETURNED);
        assertThat(lifted).as("the taint goes before the row is closed").containsExactly(Phase.RETURNING);
    }

    @Test
    void aNodeOfTheSameNameIsNotShownAsOut() {
        Maintenance m = inMaintenance("gpu-1");
        assertThat(service.nodes().getFirst().maintenance().id()).isEqualTo(m.id());
        cluster.add("gpu-1", 4);
        assertThat(service.nodes().getFirst().maintenance()).isNull();
    }

    @Test
    void r11TimeWithoutAReplicaDoesNotCount() {
        Maintenance m = inMaintenance("gpu-1");
        service.complete(ROOT, m.id());
        passes(1);
        jdbc.sql("UPDATE node_maintenances SET checks_since = checks_since - interval '1 hour', checks_at = checks_at - interval '31 seconds' WHERE id = ?")
                .param(m.id()).update();
        passes(2);
        assertThat(now(m).phase()).isEqualTo(Phase.VERIFYING);
        settleTimePasses(m);
        passes(2);
        assertThat(now(m).phase()).isEqualTo(Phase.RETURNED);
    }

    @Test
    void r11AnOldDecisionToReturnIsCheckedAgain() {
        Maintenance m = inMaintenance("gpu-1");
        service.complete(ROOT, m.id());
        passes(1);
        settleTimePasses(m);
        passes(1);
        assertThat(now(m).phase()).isEqualTo(Phase.RETURNING);
        cluster.health("gpu-1", true, 0);
        passes(1);
        assertThat(now(m).phase()).isEqualTo(Phase.VERIFYING);
        assertThat(cluster.taint("gpu-1")).isEqualTo(m.id().toString());
    }

    @Test
    void r11ANodeThatFailsWithoutTheTaintGoesOutAgain() {
        Maintenance m = inMaintenance("gpu-1");
        service.complete(ROOT, m.id());
        passes(1);
        settleTimePasses(m);
        passes(1);
        assertThat(now(m).phase()).isEqualTo(Phase.RETURNING);
        cluster.taint("gpu-1", null);
        cluster.health("gpu-1", false, 4);
        passes(2);
        assertThat(now(m).phase()).isEqualTo(Phase.VERIFYING);
        assertThat(cluster.taint("gpu-1")).isEqualTo(m.id().toString());
        cluster.health("gpu-1", true, 4);
        passes(1);
        settleTimePasses(m);
        passes(2);
        assertThat(now(m).phase()).isEqualTo(Phase.RETURNED);
    }

    @Test
    void r12AReplacedOrMissingNodeIsLeftAlone() {
        Maintenance m = inMaintenance("gpu-1");
        cluster.add("gpu-1", 4);
        cluster.pod("gpu-1", "new", false, true);
        int writes = cluster.writes;
        passes(2);
        assertThat(now(m).phase()).isEqualTo(Phase.ABANDONED);
        assertThat(cluster.writes).isEqualTo(writes);
        assertThat(cluster.podsOn("gpu-1")).hasSize(1);

        Maintenance gone = inMaintenance("gpu-2");
        cluster.nodes.remove("gpu-2");
        passes(1);
        assertThat(now(gone).phase()).isEqualTo(Phase.ABANDONED);
    }

    @Test
    void r12ANodeReplacedDuringThePassKeepsItsPods() {
        request("gpu-1");
        passes(1);
        cluster.hook = call -> {
            if (call.equals("before pods")) {
                cluster.hook = c -> {};
                cluster.add("gpu-1", 4);
                cluster.pod("gpu-1", "new", false, true);
            }
        };
        passes(2);
        assertThat(cluster.podsOn("gpu-1")).extracting("name").containsExactly("new");
        assertThat(cluster.evicted).isEmpty();
    }

    @Test
    void r10ADrainDuringWhichTheTaintWasLostIsNotOver() {
        for (Runnable lost : List.<Runnable>of(() -> cluster.taint("gpu-1", null), () -> cluster.weaken("gpu-1"))) {
            Maintenance m = request("gpu-1");
            passes(1);
            assertThat(now(m).phase()).isEqualTo(Phase.DRAINING);
            cluster.hook = call -> {
                if (call.equals("before pods")) {
                    cluster.hook = c -> {};
                    lost.run();
                }
            };
            passes(1);
            assertThat(now(m).phase()).isEqualTo(Phase.DRAINING);
            passes(1);
            assertThat(now(m).phase()).isEqualTo(Phase.IN_MAINTENANCE);
            assertThat(cluster.find("gpu-1").orElseThrow().blockedFor(m.id())).isTrue();
            service.complete(ROOT, m.id());
            passes(1);
            settleTimePasses(m);
            passes(2);
            assertThat(now(m).phase()).isEqualTo(Phase.RETURNED);
        }
    }

    @Test
    void r11ANodeIsCheckedAsItIsAfterASlowDrainBeforeIt() {
        limit(2);
        Maintenance slow = inMaintenance("gpu-1");
        Maintenance m = inMaintenance("gpu-2");
        service.complete(ROOT, m.id());
        passes(1);
        settleTimePasses(m);
        cluster.hook = call -> {
            if (call.equals("before pods")) {
                cluster.hook = c -> {};
                cluster.health("gpu-2", false, 4);
            }
        };
        passes(1);
        assertThat(now(slow).phase()).isEqualTo(Phase.IN_MAINTENANCE);
        assertThat(now(m).phase()).isEqualTo(Phase.VERIFYING);
        assertThat(now(m).blockedBy()).isEqualTo("the node is not Ready");
    }

    @Test
    void aForeignMaintenanceTaintIsNotTaken() {
        cluster.taint("gpu-1", "somebody");
        Maintenance m = request("gpu-1");
        passes(3);
        assertThat(now(m).phase()).isEqualTo(Phase.BLOCKING);
        assertThat(now(m).blockedBy()).contains("somebody");
        service.cancel(ROOT, m.id());
        passes(1);
        assertThat(now(m).phase()).isEqualTo(Phase.CANCELLED);
        assertThat(cluster.taint("gpu-1")).isEqualTo("somebody");
    }

    @Test
    void aCancelEndsWhereNoWorkCanHaveStarted() {
        cluster.held.add("held");
        cluster.pod("gpu-1", "held", false, true);
        Maintenance m = request("gpu-1");
        assertThatThrownBy(() -> service.complete(ROOT, m.id())).isInstanceOf(MaintenanceConflictException.class);
        passes(2);
        Maintenance waiting = request("gpu-3");
        assertThat(service.cancel(ROOT, waiting.id()).phase()).as("it never touched its node").isEqualTo(Phase.CANCELLED);
        service.cancel(ROOT, m.id());
        assertThat(service.cancel(ROOT, m.id()).phase()).isEqualTo(Phase.CANCELLING);
        passes(1);
        assertThat(service.cancel(ROOT, m.id()).phase()).isEqualTo(Phase.CANCELLED);
        assertThat(cluster.taint("gpu-1")).isNull();

        Maintenance out = inMaintenance("gpu-2");
        assertThatThrownBy(() -> service.cancel(ROOT, out.id())).isInstanceOf(MaintenanceConflictException.class);
    }

    @Test
    void aCancelDuringADrainEndsTheEvictions() {
        cluster.pod("gpu-1", "first", false, true);
        cluster.pod("gpu-1", "second", false, true);
        Maintenance m = request("gpu-1");
        passes(1);
        cluster.hook = call -> {
            if (call.equals("after evict")) {
                cluster.hook = c -> {};
                service.cancel(ROOT, m.id());
            }
        };
        passes(2);
        assertThat(cluster.evicted).hasSize(1);
        assertThat(now(m).phase()).isEqualTo(Phase.CANCELLED);
    }

    @Test
    void r15AStalledReplicasTaintIsTakenOffLater() {
        Maintenance m = request("gpu-1");
        List<String> late = new ArrayList<>();
        cluster.hook = call -> {
            if (call.equals("before block")) {
                cluster.hook = c -> late.add(c + " " + cluster.taint("gpu-1"));
                // While this replica stalls, the maintenance is cancelled and another replica closes it.
                service.cancel(ROOT, m.id());
                new MaintenanceReconciler(cluster, store, props).reconcile();
                assertThat(now(m).phase()).isEqualTo(Phase.CANCELLED);
            }
        };
        passes(1);
        assertThat(late).as("the case the sweep is for").contains("after block " + m.id());
        assertThat(cluster.taint("gpu-1")).isNull();
        cluster.hook = c -> {};

        String unknown = UUID.randomUUID().toString();
        cluster.taint("gpu-1", unknown);
        passes(1);
        assertThat(cluster.taint("gpu-1")).as("an id the database does not know").isEqualTo(unknown);
    }

    @Test
    void oneThatFailsDoesNotHoldTheOthers() {
        limit(2);
        cluster.pod("gpu-1", "broken", false, true);
        Maintenance first = request("gpu-1");
        Maintenance second = request("gpu-2");
        cluster.hook = call -> {
            if (call.equals("before evict")) {
                throw new IllegalStateException("planted");
            }
        };
        passes(3);
        assertThat(now(first).phase()).isEqualTo(Phase.DRAINING);
        assertThat(now(second).phase()).isEqualTo(Phase.IN_MAINTENANCE);
        cluster.hook = call -> {
            throw new ClusterUnavailableException("planted", null);
        };
        passes(1);
        assertThat(now(first).phase()).isEqualTo(Phase.DRAINING);
    }

    @Test
    void r17WhatAPersonAsksIsInTheAuditLog() {
        Maintenance m = inMaintenance("gpu-1");
        service.complete(ROOT, m.id());
        service.complete(ROOT, m.id());
        assertThat(jdbc.sql("SELECT action FROM audit_log WHERE detail->>'maintenance' = ? ORDER BY id").param(m.id().toString())
                .query(String.class).list()).containsExactly("node_maintenance.request", "node_maintenance.complete");
    }

    @Test
    void r19OffRefusesAndReadsNothing() {
        var off = new NodeMaintenanceService(null, null, new MaintenanceProperties(false, 1, Duration.ofSeconds(5), SETTLE));
        UUID id = UUID.randomUUID();
        List<Runnable> all = List.of(off::nodes, off::newest, () -> off.detail(id), () -> off.complete(ROOT, id), () -> off.cancel(ROOT, id),
                () -> off.request(ROOT, new Request("k", "gpu-1", "r", null)));
        for (Runnable r : all) {
            assertThatThrownBy(r::run).isInstanceOf(MaintenanceOffException.class);
        }
    }

    /**
     * R13 and R14: three nodes, and at every write of the cluster the process may die or another replica may run a whole pass.
     * Whatever happened, each maintenance ends once, in the order of the states, and leaves no taint.
     */
    @Test
    void r13AnyCrashAndAnyOverlapReachTheSameEnd() {
        int deaths = 0;
        int overlaps = 0;
        for (int seed = 0; seed < 150; seed++) {
            Random random = new Random(seed);
            int[] met = new int[2];
            one(seed, random, met);
            deaths += met[0];
            overlaps += met[1];
        }
        assertThat(deaths).isGreaterThan(200);
        assertThat(overlaps).isGreaterThan(200);
    }

    private void one(int seed, Random random, int[] met) {
        cluster.nodes.clear();
        cluster.pods.clear();
        cluster.evicted.clear();
        List<Maintenance> all = new ArrayList<>();
        limit(1 + random.nextInt(2));
        for (String node : List.of("gpu-1", "gpu-2", "gpu-3")) {
            cluster.add(node, 4);
            for (int i = random.nextInt(4); i > 0; i--) {
                cluster.pod(node, "p" + i, random.nextInt(4) == 0, true);
            }
            all.add(request(node));
        }
        boolean[] inside = {false};
        cluster.hook = call -> {
            int dice = random.nextInt(10);
            if (dice == 0) {
                met[0]++;
                throw new Died();
            }
            if (dice <= 2 && !inside[0]) {
                inside[0] = true;
                met[1]++;
                try {
                    if (random.nextBoolean()) {
                        somebodyActs(random, all);
                    }
                    new MaintenanceReconciler(cluster, store, props).reconcile();
                } finally {
                    inside[0] = false;
                }
            }
        };
        int passes = 0;
        while (!store.open().isEmpty()) {
            assertThat(passes++).as("seed %d ends", seed).isLessThan(300);
            try {
                loop.reconcile();
            } catch (Died e) {
                // The next pass is the service started again; it has nothing but the database and the cluster.
            }
            long out = store.open().stream().filter(m -> m.phase() != Phase.REQUESTED).count();
            assertThat(out).as("seed %d keeps the limit", seed).isLessThanOrEqualTo(props.maxNodesOut());
            somebodyActs(random, all);
            all.forEach(this::settleTimePasses);
        }
        cluster.hook = call -> {};
        passes(1);
        for (Maintenance m : all) {
            List<Phase> s = steps(m);
            assertThat(s).as("seed %d records each step once", seed).doesNotHaveDuplicates();
            assertThat(s).as("seed %d", seed).isSubsetOf(Phase.values()).isSortedAccordingTo((a, b) -> a.compareTo(b));
            assertThat(s.getLast()).as("seed %d", seed).isIn(Phase.RETURNED, Phase.CANCELLED);
            if (s.contains(Phase.IN_MAINTENANCE)) {
                assertThat(cluster.podsOn(m.nodeName())).as("seed %d drains", seed).allMatch(p -> p.stays());
            }
            assertThat(cluster.taint(m.nodeName())).as("seed %d leaves no taint", seed).isNull();
        }
        assertThat(cluster.evicted).as("seed %d", seed).noneMatch(p -> p.stays());
    }

    private void somebodyActs(Random random, List<Maintenance> all) {
        for (Maintenance m : all) {
            Maintenance now = now(m);
            if (now.phase() == Phase.IN_MAINTENANCE) {
                service.complete(ROOT, m.id());
            } else if (now.phase().cancellable() && random.nextInt(12) == 0) {
                service.cancel(ROOT, m.id());
            }
        }
    }
}
