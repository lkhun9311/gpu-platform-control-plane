package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/gateway"
)

// A gateway without a ledger serves every request and bills none, and three replicas once ran that way with nothing in
// their logs.
// Mutation that turns this red: return from startUsageLedger without the line, or write it when a ledger is kept.
func TestAGatewayThatDoesNotMeterSaysSoAtStart(t *testing.T) {
	const said = "this gateway does not meter usage"
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("t"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		flags usageFlags
		want  int
	}{
		"no ledger": {usageFlags{}, 1},
		"a ledger":  {usageFlags{ledgerPath: filepath.Join(t.TempDir(), "usage.db"), tokenFile: token}, 0},
	} {
		var lines []string
		log := funcr.New(func(_, args string) { lines = append(lines, args) }, funcr.Options{})
		steps, err := startUsageLedger(logr.NewContext(context.Background(), log), &gateway.Server{}, c.flags)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		runExitSteps(context.Background(), steps...)
		all := strings.Join(lines, "\n")
		if got := strings.Count(all, said); got != c.want {
			t.Errorf("%s: said %q %d time(s), want %d; log:\n%s", name, said, got, c.want, all)
		}
		if c.want == 1 && !strings.Contains(all, "--usage-ledger-path") {
			t.Errorf("%s: the line does not name the flag that turns metering on: %s", name, all)
		}
	}
}
