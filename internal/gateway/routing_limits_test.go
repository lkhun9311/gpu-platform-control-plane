package gateway

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// The tests in this file pin where PrefixAffinity stops being correct.
// Each one asserts the current behaviour, which is a limitation, so a change that fixes it turns the test red and the
// test is then rewritten to assert the fix.
// The numbers they log on the committed trace are what the limitation costs under that trace's load.

const (
	sharedTraceDir   = "../../hack/prefix-route/2026-12-08-gpu-case/prefix-route-study/traces/"
	sharedTraceName  = "shared-942"
	sharedTraceModel = "Qwen/Qwen2.5-3B-Instruct"
)

// limitTraceRow is the part of a shared-prefix trace row the router's decision depends on.
type limitTraceRow struct {
	Index          int    `json:"index"`
	OffsetMs       int64  `json:"offsetMs"`
	Tenant         string `json:"tenant"`
	PromptLenChars int    `json:"promptLenChars"`
	PrefixGroup    int    `json:"prefixGroup"`
	PrefixChars    int    `json:"prefixChars"`
	PromptSeed     int64  `json:"promptSeed"`
}

// readSharedTrace reads the committed trace and refuses it unless its checksum is the one its manifest records, so the
// numbers logged below are about that trace and no edited copy of it.
func readSharedTrace(t *testing.T) []limitTraceRow {
	t.Helper()
	raw, err := os.ReadFile(sharedTraceDir + sharedTraceName + ".jsonl")
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := os.ReadFile(sharedTraceDir + sharedTraceName + ".manifest.yaml")
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	if want := "traceChecksum: " + hex.EncodeToString(sum[:]); !strings.Contains(string(manifest), want) {
		t.Fatalf("the trace's checksum is not the one its manifest records (%s)", want)
	}
	var rows []limitTraceRow
	sc := bufio.NewScanner(strings.NewReader(string(raw)))
	for sc.Scan() {
		var r limitTraceRow
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			t.Fatal(err)
		}
		rows = append(rows, r)
	}
	if len(rows) == 0 || rows[0].PrefixChars <= 0 {
		t.Fatalf("%d rows, or not a shared-prefix trace", len(rows))
	}
	return rows
}

// limitFill is filler text that is the same for the same length.
func limitFill(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.Repeat("filler text. ", n/13+1)[:n]
}

// limitTracePrompt is a stand-in for bench.PromptForRow, which this package cannot import because internal/bench
// imports it.
// The router's decision depends only on which leading whole chunks two prompts share, and this stand-in keeps that
// structure: the group header and the request header are bench's own formats at bench's own offsets.
// Checked once against bench.PromptForRow over every pair of the trace's 482 rows, as "user\x00<prompt>\x00" at
// 256-character chunks: all 115,921 pairs share the same number of whole chunks (156 within a group, 0 across), and
// every prompt is 160 chunks long.
func limitTracePrompt(r limitTraceRow) string {
	gh := fmt.Sprintf("System prompt %d of the prefix-routing study.\n", r.PrefixGroup)
	own := fmt.Sprintf("Request %d-%d.\n", r.PromptSeed, r.Index)
	return "user\x00" + gh + limitFill(r.PrefixChars-len(gh)) + own + limitFill(r.PromptLenChars-r.PrefixChars-len(own)) + "\x00"
}

func engineRefs() []*BackendRef {
	return []*BackendRef{routeRef("engine-0", platformv1.RoutingPolicyPrefixAffinity),
		routeRef("engine-1", platformv1.RoutingPolicyPrefixAffinity)}
}

// replayStats is what one replay of the trace through some number of gateway replicas measured.
type replayStats struct {
	// repeats are requests whose group an earlier request already sent; cached are those of them some engine still
	// held, and against are those of them sent to an engine that did not.
	repeats, cached, against int
	// coldRepeats are repeats the chosen engine did not hold, whatever the reason.
	coldRepeats int
	// falseMatches are decisions the router made as a prefix match onto an engine that did not hold the prefix.
	falseMatches int
	// lastFalseMatch is the trace index of the last false match, -1 if none.
	lastFalseMatch int
	// bothHeld is how many groups both engines held at the end, each a second copy of a prefix in KV cache.
	bothHeld int
	// believed[r][e] is how many of the trace's groups replica r believed engine e held at the end, and truth[e] how
	// many engine e did hold.
	believed [][2]int
	truth    [2]int
}

// replayTrace sends the trace through replicas routers, row i through router i mod replicas, as a Service balancing
// round robin would, every request finishing before the next arrives.
//
// The engines' caches are modelled by one more prefixIndex of the same size that records every request where it
// actually went, which is exactly what a single gateway's index would believe.
// So with one replica the model and the router agree by construction, and any disagreement with more is the split.
// Requests finish at once, so no queue forms and the load escape never fires: what is measured is the index split
// alone.
//
// restartAt, when not negative, empties engine-0's modelled cache before row restartAt, as an engine Pod replaced
// behind the same InferenceDeployment would; the routers are not told, because nothing in the gateway is.
func replayTrace(t *testing.T, rows []limitTraceRow, replicas, restartAt int) replayStats {
	t.Helper()
	cfg := DefaultRoutingConfig()
	routers := make([]*router, replicas)
	for i := range routers {
		routers[i] = newRouter(cfg)
	}
	engines := newPrefixIndex(cfg.CapacityChunks, cfg.MaxBackends)
	keys := []string{routeKey(engineRefs()[0]), routeKey(engineRefs()[1])}
	seen := map[int]bool{}
	firstOf := map[int]limitTraceRow{}
	st := replayStats{lastFalseMatch: -1}
	for i, row := range rows {
		if i == restartAt {
			delete(engines.backends, keys[0])
		}
		prompt := limitTracePrompt(row)
		chain := prefixChain(row.Tenant, sharedTraceModel, prompt, cfg.ChunkChars, cfg.MaxChunks)
		_, dec := routers[i%replicas].route(engineRefs(), platformv1.RoutingPolicyPrefixAffinity, row.Tenant,
			sharedTraceModel, func() string { return prompt })
		chosen := routeKey(dec.backend)
		holds := engines.matched(chosen, chain) > 0
		if dec.reason == routePrefixMatch && !holds {
			st.falseMatches++
			st.lastFalseMatch = i
		}
		if seen[row.PrefixGroup] {
			st.repeats++
			if !holds {
				st.coldRepeats++
			}
			if engines.matched(keys[0], chain) > 0 || engines.matched(keys[1], chain) > 0 {
				st.cached++
				if !holds {
					st.against++
				}
			}
		} else {
			seen[row.PrefixGroup] = true
			firstOf[row.PrefixGroup] = row
		}
		engines.record(chosen, chain)
		dec.done()
	}
	st.believed = make([][2]int, replicas)
	for _, row := range firstOf {
		chain := prefixChain(row.Tenant, sharedTraceModel, limitTracePrompt(row), cfg.ChunkChars, cfg.MaxChunks)
		held := 0
		for e, k := range keys {
			if engines.matched(k, chain) > 0 {
				st.truth[e]++
				held++
			}
			for r := range routers {
				if routers[r].index.matched(k, chain) > 0 {
					st.believed[r][e]++
				}
			}
		}
		if held == 2 {
			st.bothHeld++
		}
	}
	return st
}

func ratio(n, d int) string {
	return fmt.Sprintf("%d/%d = %.1f%%", n, d, 100*float64(n)/float64(max(d, 1)))
}

// The router's index and counts live in one process, so two gateway replicas behind a Service each see half the
// requests and each index knows only the prefixes its own half sent.
// A repeat whose group the other replica placed is unmatched here, so least-queue's rotation places it, half the time
// on the engine without the prefix, and a second copy of the prefix is then cached there.
// Mutation that turns this red: share one router between the replicas, as a shared index would.
func TestPrefixAffinityAcrossTwoReplicasLimitation(t *testing.T) {
	rows := readSharedTrace(t)
	one := replayTrace(t, rows, 1, -1)
	two := replayTrace(t, rows, 2, -1)
	for _, c := range []struct {
		name string
		st   replayStats
	}{{"one replica", one}, {"two replicas", two}} {
		t.Logf("%s: repeats against a cached engine %s; repeats cold on the chosen engine %s; groups held by both "+
			"engines %d; engines hold %v groups; replicas believe %v", c.name, ratio(c.st.against, c.st.cached),
			ratio(c.st.coldRepeats, c.st.repeats), c.st.bothHeld, c.st.truth, c.st.believed)
	}
	// One replica's index is the engines' model, so it can never send a repeat away from a cached engine.
	if one.against != 0 || one.falseMatches != 0 {
		t.Fatalf("one replica went against a cached engine %d times, falsely matched %d", one.against, one.falseMatches)
	}
	// Two replicas do, on a large share of repeats; the bound is loose so that only the split itself is pinned.
	if two.against*10 < two.cached {
		t.Fatalf("two replicas went against a cached engine on only %s of repeats", ratio(two.against, two.cached))
	}
	// Each replica believes fewer groups on each engine than the engine holds.
	for r, b := range two.believed {
		for e := range b {
			if b[e] >= two.truth[e] {
				t.Fatalf("replica %d believes %d groups on engine %d, which holds %d", r, b[e], e, two.truth[e])
			}
		}
	}
}

// The outstanding counts are per process too, so a replica reads an engine another replica has queued as idle, and the
// load escape and LeastQueue decide on half the queue.
// Mutation that turns this red: share one router between the replicas.
func TestOutstandingCountsArePerReplicaLimitation(t *testing.T) {
	a, b := testRouter(), testRouter()
	var held []routingDecision
	for range 4 {
		_, d := a.route(twoRefs(platformv1.RoutingPolicyLeastQueue), platformv1.RoutingPolicyLeastQueue, "t", "m", nil)
		held = append(held, d)
	}
	_, d := b.route(twoRefs(platformv1.RoutingPolicyLeastQueue), platformv1.RoutingPolicyLeastQueue, "t", "m", nil)
	held = append(held, d)
	if d.load != 0 || d.least != 0 {
		t.Fatalf("replica b saw load %d/%d with 4 requests outstanding through replica a", d.load, d.least)
	}
	for _, h := range held {
		h.done()
	}
}

// The index records a prefix at decision time, so a request refused after it was routed leaves the belief that its
// engine holds a prefix it never computed.
// Nothing removes the belief but eviction, by the backend's LRU or by dropping the least recent of more than
// MaxBackends backends.
// The next request with that prefix is sent there as a match until then, and this test measures how many of the
// trace's requests that window lasts.
// Mutation that turns this red: record the prefix only once a backend has answered it.
func TestPrefixIndexRecordsARefusedRequestLimitation(t *testing.T) {
	rows := readSharedTrace(t)
	cfg := DefaultRoutingConfig()
	r := newRouter(cfg)
	tenant := rows[0].Tenant
	// A prefix no row of the trace shares, so only the LRU can remove it.
	refused := "user\x00" + limitFill(rows[0].PromptLenChars) + "\x00"
	_, dec := r.route(engineRefs(), platformv1.RoutingPolicyPrefixAffinity, tenant, sharedTraceModel,
		func() string { return refused })
	// The engine answered 429 or 503, or admission refused: either way the request ends with nothing computed.
	dec.done()
	victim := routeKey(dec.backend)
	chain := prefixChain(tenant, sharedTraceModel, refused, cfg.ChunkChars, cfg.MaxChunks)
	_, again := r.route(engineRefs(), platformv1.RoutingPolicyPrefixAffinity, tenant, sharedTraceModel,
		func() string { return refused })
	again.done()
	if again.reason != routePrefixMatch || again.matched != len(chain) || routeKey(again.backend) != victim {
		t.Fatalf("after a refusal the same prefix went %s for %s with %d matched", routeKey(again.backend), again.reason,
			again.matched)
	}
	// Start over so the measurement counts from the refusal alone, the second request above having made it true.
	r = newRouter(cfg)
	_, dec = r.route(engineRefs(), platformv1.RoutingPolicyPrefixAffinity, tenant, sharedTraceModel,
		func() string { return refused })
	dec.done()
	victim = routeKey(dec.backend)
	evictedAt := -1
	for i, row := range rows {
		prompt := limitTracePrompt(row)
		_, d := r.route(engineRefs(), platformv1.RoutingPolicyPrefixAffinity, row.Tenant, sharedTraceModel,
			func() string { return prompt })
		d.done()
		if r.index.matched(victim, chain) == 0 {
			evictedAt = i
			break
		}
	}
	if evictedAt < 0 {
		t.Logf("a refused %d-chunk prefix was still believed on %s after all %d of the trace's requests (%d ms)",
			len(chain), victim, len(rows), rows[len(rows)-1].OffsetMs)
	} else {
		t.Logf("a refused %d-chunk prefix stayed believed on %s for %d of the trace's %d requests (%d ms)",
			len(chain), victim, evictedAt, len(rows), rows[evictedAt].OffsetMs)
	}
	if evictedAt == 0 {
		t.Fatal("the refused prefix was forgotten at once")
	}
}

// Nothing tells the router an engine restarted: the index is keyed by the InferenceDeployment, which outlives its
// Pods, and has no way to forget one backend.
// So every prefix it placed there is still a match, and the load escape still credits the match as saved prefill: at
// the registered sizes a 156-chunk match is held against a queue up to 19 requests deeper than the least loaded
// engine, for a prefill the restarted engine must now do in full.
// Mutation that turns this red: drop a backend's index entry when its engine is replaced.
func TestPrefixIndexSurvivesEngineRestartLimitation(t *testing.T) {
	cfg := DefaultRoutingConfig()
	r := newRouter(cfg)
	rows := readSharedTrace(t)
	prompt := limitTracePrompt(rows[0])
	_, d := r.route(engineRefs(), platformv1.RoutingPolicyPrefixAffinity, rows[0].Tenant, sharedTraceModel,
		func() string { return prompt })
	d.done()
	cached := d.backend
	// The engine restarts here; there is nothing to call, which is the limitation.
	// Then other traffic queues on it, which addOutstanding stands in for.
	r.mu.Lock()
	r.addOutstanding(cached, 19)
	r.mu.Unlock()
	other := limitTraceRow{Index: rows[0].Index + 100000, Tenant: rows[0].Tenant, PromptLenChars: rows[0].PromptLenChars,
		PrefixGroup: rows[0].PrefixGroup, PrefixChars: rows[0].PrefixChars, PromptSeed: rows[0].PromptSeed}
	otherPrompt := limitTracePrompt(other)
	_, d = r.route(engineRefs(), platformv1.RoutingPolicyPrefixAffinity, other.Tenant, sharedTraceModel,
		func() string { return otherPrompt })
	d.done()
	if d.reason != routePrefixMatch || routeKey(d.backend) != routeKey(cached) || d.load != 19 || d.least != 0 {
		t.Fatalf("after a restart the prefix went %s for %s at load %d/%d", routeKey(d.backend), d.reason, d.load, d.least)
	}
	t.Logf("after the restart: %s, %d of %d chunks matched, held at load %d against %d", d.reason, d.matched, d.total,
		d.load, d.least)
	r.mu.Lock()
	r.addOutstanding(cached, -19)
	r.mu.Unlock()

	// On the committed trace, an engine restarted halfway costs one false match per group the index placed there.
	st := replayTrace(t, rows, 1, len(rows)/2)
	t.Logf("engine-0 restarted before request %d of %d: %d false prefix matches, the last at request %d; repeats cold %s",
		len(rows)/2, len(rows), st.falseMatches, st.lastFalseMatch, ratio(st.coldRepeats, st.repeats))
	if st.falseMatches == 0 {
		t.Fatal("a restart mid-trace produced no false match")
	}
}

// The index key is the InferenceDeployment's namespace and name whenever it has one, so a backend whose address
// changed, a Service recreated or a Pod replaced, keeps every prefix recorded under the old one.
// Mutation that turns this red: key the index by URL, or by anything that changes with the Pods.
func TestPrefixIndexKeysOnDeploymentNotAddressLimitation(t *testing.T) {
	r := testRouter()
	prompt := func() string { return strings.Repeat("p", 64) }
	_, d := r.route(twoRefs(platformv1.RoutingPolicyPrefixAffinity), platformv1.RoutingPolicyPrefixAffinity, "t", "m", prompt)
	d.done()
	moved := twoRefs(platformv1.RoutingPolicyPrefixAffinity)
	for _, b := range moved {
		b.URL, _ = url.Parse("http://" + b.Name + "-new.ns.svc:8000")
	}
	_, d2 := r.route(moved, platformv1.RoutingPolicyPrefixAffinity, "t", "m", prompt)
	d2.done()
	if d2.reason != routePrefixMatch || d2.backend.Name != d.backend.Name {
		t.Fatalf("a new address lost the prefix: %s for %s", d2.backend.Name, d2.reason)
	}
}

// One backend is one Service, and its Engines may be several: the index believes the Service holds a prefix, while
// the Service sends the request to whichever engine it picks.
// The router never reads Engines, so a match to a multi-engine backend is reported the same as one to a single engine.
// Mutation that turns this red: make PrefixAffinity discount or refuse a backend whose Engines exceeds one.
func TestPrefixAffinityTreatsAMultiEngineServiceAsOneCacheLimitation(t *testing.T) {
	r := testRouter()
	refs := func() []*BackendRef {
		rs := twoRefs(platformv1.RoutingPolicyPrefixAffinity)
		for _, b := range rs {
			b.Engines = 4
		}
		return rs
	}
	prompt := func() string { return strings.Repeat("q", 64) }
	_, d := r.route(refs(), platformv1.RoutingPolicyPrefixAffinity, "t", "m", prompt)
	d.done()
	_, d2 := r.route(refs(), platformv1.RoutingPolicyPrefixAffinity, "t", "m", prompt)
	d2.done()
	if d2.reason != routePrefixMatch || d2.matched != d2.total {
		t.Fatalf("a four-engine backend matched %d of %d for %s", d2.matched, d2.total, d2.reason)
	}
}
