package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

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
		stop, err := startUsageLedger(context.Background(), s, configure(s))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		stop()
	}
	if _, err := startUsageLedger(context.Background(), &gateway.Server{}, usageFlags{tokenFile: token}); err == nil {
		t.Fatal("a usage token with no ledger was accepted")
	}
}
