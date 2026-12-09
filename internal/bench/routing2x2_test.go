package bench

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The 2×2 must replay the load the 2026-12-08 rows came from, or its PrefixAffinity cells would not be a repeat of
// that run's under a second engine setting.
// Mutation that turns this red: change any value of StudyRouting2x2's PrefixLoad, or its pool.
func TestRouting2x2ReplaysThePrefixStudysLoad(t *testing.T) {
	prefix, _ := LookupStudy(StudyPrefixRoute)
	st, ok := LookupStudy(StudyRouting2x2)
	if !ok || st.PrefixLoad == nil || st.Arrivals != ArrivalsSharedPrefix {
		t.Fatalf("study %s is not registered with a shared-prefix load", StudyRouting2x2)
	}
	if *st.PrefixLoad != *prefix.PrefixLoad {
		t.Errorf("load %+v, want the prefix study's %+v", *st.PrefixLoad, *prefix.PrefixLoad)
	}
	if st.SenderPoolSize != prefix.SenderPoolSize || st.FixesOutputAtCap != prefix.FixesOutputAtCap ||
		st.RecordsReplayTiming != prefix.RecordsReplayTiming {
		t.Errorf("sender or trace settings differ from the prefix study's")
	}
}

// The runner splits each arm into a policy and a budget, so the four names are pinned exactly.
// Mutation that turns this red: drop a budget, or change the "-mbt" separator.
func TestRouting2x2ArmsAreTheFourCells(t *testing.T) {
	st, _ := LookupStudy(StudyRouting2x2)
	want := []string{"PrefixAffinity-mbt512", "PrefixAffinity-mbt2048", "PendingPrefill-mbt512", "PendingPrefill-mbt2048"}
	if !slices.Equal(st.Arms, want) {
		t.Errorf("arms %v, want %v", st.Arms, want)
	}
}

// The registration freezes seed 942, the prefix study's block, and 945, the new one, before any paid run.
// The runner refuses a regenerated trace whose checksum is not listed, so the generator must still produce these.
// shared-942 must also equal the prefix study's own frozen checksum, which is what makes its cells comparable with
// the 2026-12-08 rows.
// Mutation that turns this red: change a checksum in either frozen file, or the 2×2 study's load.
func TestRouting2x2TracesMatchTheFrozenChecksums(t *testing.T) {
	dir := filepath.Join("..", "..", "hack", "eks-serve", "prefix-route-study")
	frozen := func(name string) map[string]string {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for line := range strings.SplitSeq(strings.TrimSpace(string(raw)), "\n") {
			sum, file, ok := strings.Cut(line, "  ")
			if !ok {
				t.Fatalf("%s: line %q is not a sha256sum line", name, line)
			}
			out[strings.TrimSuffix(file, ".jsonl")] = sum
		}
		return out
	}
	mine, prefix := frozen("frozen-traces-routing-2x2.sha256"), frozen("frozen-traces.sha256")
	if len(mine) != 2 || mine["shared-942"] == "" || mine["shared-945"] == "" {
		t.Fatalf("the 2×2 freezes %v, want shared-942 and shared-945", mine)
	}
	if mine["shared-942"] != prefix["shared-942"] {
		t.Errorf("shared-942 is frozen as %s here and %s in the prefix study", mine["shared-942"], prefix["shared-942"])
	}
	st, _ := LookupStudy(StudyRouting2x2)
	for block, seed := range map[string]int64{"shared-942": 942, "shared-945": 945} {
		rows, err := GeneratePrefixTrace(*st.PrefixLoad, seed, false)
		if err != nil {
			t.Fatal(err)
		}
		if err := FixOutputAtCap(rows); err != nil {
			t.Fatal(err)
		}
		var b strings.Builder
		if err := WriteTrace(&b, rows); err != nil {
			t.Fatal(err)
		}
		if got := Checksum([]byte(b.String())); got != mine[block] {
			t.Errorf("%s regenerates as %s, frozen as %s", block, got, mine[block])
		}
	}
}
