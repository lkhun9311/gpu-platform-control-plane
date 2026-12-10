package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/gateway"
)

// The usage ledger never starts with an open report: with no usage token and no metrics token the process refuses,
// and with either it starts.
// Mutation that turns this red: drop the UsageAuthenticated check in startUsageLedger.
func TestUsageLedgerRefusesToStartWithoutAToken(t *testing.T) {
	dir := t.TempDir()
	ledger := filepath.Join(dir, "usage.db")
	if _, err := startUsageLedger(context.Background(), &gateway.Server{}, usageFlags{ledgerPath: ledger}); err == nil {
		t.Fatal("the usage ledger started with no token for /usage")
	}
	token := filepath.Join(dir, "token")
	if err := os.WriteFile(token, []byte("t"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, configure := range map[string]func(*gateway.Server) usageFlags{
		"usage token": func(*gateway.Server) usageFlags {
			return usageFlags{ledgerPath: filepath.Join(dir, "a.db"), tokenFile: token}
		},
		"metrics token": func(s *gateway.Server) usageFlags {
			if err := s.RequireMetricsBearerTokenFile(token); err != nil {
				t.Fatal(err)
			}
			return usageFlags{ledgerPath: filepath.Join(dir, "b.db")}
		},
	} {
		s := &gateway.Server{}
		steps, err := startUsageLedger(context.Background(), s, configure(s))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		runExitSteps(context.Background(), steps...)
	}
	if _, err := startUsageLedger(context.Background(), &gateway.Server{}, usageFlags{tokenFile: token}); err == nil {
		t.Fatal("a usage token with no ledger was accepted")
	}
}

// The ledger's exit steps are steps of exit, handed its one deadline, and run ahead of the trace flush.
// What Drain and CloseContext do with that deadline is pinned in internal/gateway and internal/usage.
// Mutations that turn this red: run the ledger's close outside runExitSteps, or after the trace flush.
func TestUsageExitStepsShareTheExitDeadline(t *testing.T) {
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("t"), 0o600); err != nil {
		t.Fatal(err)
	}
	steps, err := startUsageLedger(context.Background(), &gateway.Server{},
		usageFlags{ledgerPath: filepath.Join(t.TempDir(), "usage.db"), tokenFile: token})
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	for i := range steps {
		run, name := steps[i].run, steps[i].name
		steps[i].run = func(ctx context.Context) error {
			order = append(order, name)
			if dl, ok := ctx.Deadline(); !ok || time.Until(dl) > 0 {
				t.Errorf("%s ran without the spent exit deadline", name)
			}
			return run(ctx)
		}
	}
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Millisecond))
	defer cancel()
	runExitSteps(ctx, append(steps, exitStep{name: "flush traces", run: func(context.Context) error {
		order = append(order, "flush traces")
		return nil
	}})...)
	want := []string{"drain usage records", "close usage ledger", "flush traces"}
	if strings.Join(order, ",") != strings.Join(want, ",") {
		t.Fatalf("exit ran %v, want %v", order, want)
	}
}

// The spool is the ledger's queue, so it is refused without the ledger, refused with a bound that holds nothing, and
// with the ledger it starts and exits leaving no segment behind.
// Mutations that turn this red: drop spoolDir from the no-ledger check, or open the in-memory queue whatever the flag.
func TestUsageSpoolFlags(t *testing.T) {
	dir := t.TempDir()
	token := filepath.Join(dir, "token")
	if err := os.WriteFile(token, []byte("t"), 0o600); err != nil {
		t.Fatal(err)
	}
	spool := filepath.Join(dir, "spool")
	if _, err := startUsageLedger(context.Background(), &gateway.Server{},
		usageFlags{spoolDir: spool, spoolMaxBytes: 1 << 20}); err == nil {
		t.Fatal("a usage spool with no ledger was accepted")
	}
	if _, err := startUsageLedger(context.Background(), &gateway.Server{}, usageFlags{ledgerPath: filepath.Join(dir,
		"a.db"), tokenFile: token, spoolDir: spool, spoolMaxBytes: 0}); err == nil {
		t.Fatal("a usage spool bounded at 0 bytes was accepted")
	}
	steps, err := startUsageLedger(context.Background(), &gateway.Server{}, usageFlags{ledgerPath: filepath.Join(dir,
		"b.db"), tokenFile: token, spoolDir: spool, spoolMaxBytes: 1 << 20, spoolFsyncInterval: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(spool); err != nil || len(entries) != 1 {
		t.Fatalf("the spool holds %v (%v), want its one active segment", entries, err)
	}
	runExitSteps(context.Background(), steps...)
	if entries, err := os.ReadDir(spool); err != nil || len(entries) != 0 {
		t.Fatalf("a clean exit left %v (%v) in the spool", entries, err)
	}
}
