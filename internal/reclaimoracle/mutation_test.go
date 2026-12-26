package reclaimoracle

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// mutations are single changes to the oracle's rules, each of which has to turn a fixture red.
var mutations = []struct{ name, file, from, to string }{
	{"the cohort's unused quota is not shared", "oracle.go", "left = left.add(c.Queues[i].Nominal).sub(usage[i])", "if i == q {\n\t\t\tleft = left.add(c.Queues[i].Nominal).sub(usage[i])\n\t\t}"},
	{"the borrowing limit is ignored", "oracle.go", "if limit != noBorrowLimit {", "if limit < noBorrowLimit {"},
	{"staying inside the quota is not asked for", "oracle.go", "(!borrow && usage[q][r]+need[r] > c.Queues[q].Nominal[r])", "false"},
	{"nodes are not looked at", "oracle.go", "(!c.Topology || c.placeable(free))", "(!c.Topology || c.placeable(free) || true)"},
	{"nodes are looked at where Kueue does not know them", "oracle.go", "(!c.Topology || c.placeable(free))", "c.placeable(free)"},
	{"pods that need one node may stand apart", "oracle.go", "return !c.OneNode && total", "return total"},
	{"pods may never stand apart", "oracle.go", "return !c.OneNode && total", "return false && total"},
	{"a queue at its nominal quota can be taken from", "oracle.go", "usage[j.Queue][r] > c.Queues[j.Queue].Nominal[r]", "usage[j.Queue][r] >= c.Queues[j.Queue].Nominal[r]"},
	{"any resource above nominal opens a queue", "oracle.go", "m[r] && j.PerPod[r] > 0 && usage", "m[r] && usage"},
	{"the queue is not checked again after each job", "oracle.go", "usage, _ := c.used(s)", "usage, _ := c.used(0)"},
	{"every policy allows everyone", "oracle.go", "\tp := c.Reclaim\n", "\tp := c.Reclaim\n\tif j.Queue >= 0 {\n\t\treturn true\n\t}\n"},
	{"equal priority counts as lower", "oracle.go", "case LowerPriority:\n\t\treturn j.Priority < c.Owner.Priority", "case LowerPriority:\n\t\treturn j.Priority <= c.Owner.Priority"},
	{"newer is read as older", "oracle.go", "j.At > c.Owner.At", "j.At < c.Owner.At"},
	{"the same queue follows the cohort's policy", "oracle.go", "p = c.WithinQueue", "p = c.Reclaim"},
	{"a borrower may end anyone", "oracle.go", "(borrow && !c.borrowAllows(j))", "false"},
	{"a borrower may end no one", "oracle.go", "(borrow && !c.borrowAllows(j))", "borrow"},
	{"the threshold is exclusive", "oracle.go", "j.Priority <= *c.Threshold", "j.Priority < *c.Threshold"},
	{"the threshold is ignored", "oracle.go", "(c.Threshold == nil || j.Priority <= *c.Threshold)", "true"},
	{"an unserved owner is not noticed", "judge.go", "if !c.serves(victims, true) {", "if false {"},
	{"a needless victim is not noticed", "judge.go", "victims.Has(i) && c.serves(", "false && c.serves("},
	{"a borrower's victims are not checked", "judge.go", "borrows && crosses && !borrowersOnly", "false && crosses && !borrowersOnly"},
	{"a missed set is not reported", "judge.go", "if len(legal) == 0 {\n\t\t\treturn", "if len(legal) >= 0 {\n\t\t\treturn"},
	{"cost ignores cards", "judge.go", "return [4]int{s.Len(), sum[gpu], sum[cpu], top}", "return [4]int{s.Len(), 0, sum[cpu], top}"},
	{"cost ignores priority", "judge.go", "return [4]int{s.Len(), sum[gpu], sum[cpu], top}", "return [4]int{s.Len(), sum[gpu], sum[cpu], 0}"},
}

// TestAMutatedRuleTurnsAFixtureRed changes one rule at a time in a copy of the package and runs the fixtures there.
// A mutant that does not compile would also fail, so the copy is built first and a build error fails this test.
func TestAMutatedRuleTurnsAFixtureRed(t *testing.T) {
	files := []string{"cluster.go", "oracle.go", "judge.go", "fixtures_test.go"}
	run := func(t *testing.T, file, from, to string) (string, error) {
		dir := t.TempDir()
		for _, name := range files {
			raw, err := os.ReadFile(name)
			if err != nil {
				t.Fatal(err)
			}
			src := string(raw)
			if name == file {
				if strings.Count(src, from) != 1 {
					t.Fatalf("%q stands %d times in %s, so this mutation changes nothing known", from, strings.Count(src, from), name)
				}
				src = strings.Replace(src, from, to, 1)
			}
			if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module mutant\n\ngo 1.26\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		build := exec.Command("go", "test", "-vet=off", "-c", "-o", "mutant.test", ".")
		build.Dir = dir
		if out, err := build.CombinedOutput(); err != nil {
			t.Fatalf("the mutant does not compile, so it says nothing: %s", out)
		}
		tests := exec.Command(filepath.Join(dir, "mutant.test"))
		tests.Dir = dir
		out, err := tests.CombinedOutput()
		return string(out), err
	}
	if out, err := run(t, "", "", ""); err != nil {
		t.Fatalf("the unchanged copy already fails: %s", out)
	}
	for _, m := range mutations {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			if out, err := run(t, m.file, m.from, m.to); err == nil {
				t.Errorf("no fixture noticed: %s", out)
			}
		})
	}
}
