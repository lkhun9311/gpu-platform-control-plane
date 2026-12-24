package main

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/queuelab"
)

// failFirstNamespaceRead answers the first Get of the run namespace with a 503 and every later one from the fake.
func failFirstNamespaceRead(t *testing.T, s seed, objs ...client.Object) client.WithWatch {
	t.Helper()
	reads := 0
	return fake.NewClientBuilder().WithScheme(fullScheme(t)).WithObjects(objs...).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if key.Name == s.Namespace {
					reads++
					if reads == 1 {
						return apierrors.NewServiceUnavailable("etcdserver: leader changed")
					}
				}
				return cl.Get(ctx, key, obj, opts...)
			},
		}).Build()
}

// One apiserver hiccup on the first read must not cost the whole teardown.
// Ownership is decided on the first read that succeeds, and the namespace phase gates every later phase.
// Mutation that turns it red: never decide ownership after the recovery pass.
func TestTeardownDecidesOwnershipOnTheFirstReadThatSucceeds(t *testing.T) {
	s := testSeed()
	c, calls := recordCalls(t, failFirstNamespaceRead(t, s, seedOwned(t, s)...))
	now, sleep := fakeClock(time.Unix(0, 0))
	res, err := deleteTargets(context.Background(), c, s, s.TxID, now, sleep, 60*time.Second)
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if len(res.Residue) != 0 {
		for _, r := range res.Residue {
			t.Logf("residue: %s %q absence=%s", r.Observation.Target.Kind, r.Observation.Target.Name, absenceName(r.Absence))
		}
		t.Fatalf("%d object(s) left after one failed first read", len(res.Residue))
	}
	var nsDelete *recordedDelete
	for _, d := range deletesIn(*calls) {
		if d.Name == s.Namespace {
			nsDelete = &d
		}
	}
	if nsDelete == nil || nsDelete.UID != "ns-uid" {
		t.Errorf("namespace delete %+v, want one guarded by the UID the later read observed", nsDelete)
	}
}

// The later read is where ownership is decided, so it must refuse a foreign stamp exactly as the first read would have.
// Mutation that turns it red: adopt whatever the later read finds.
func TestTeardownDoesNotAdoptAForeignObjectAfterAFailedFirstRead(t *testing.T) {
	s := testSeed()
	theirs := &corev1.Namespace{}
	theirs.Name, theirs.UID = s.Namespace, "theirs"
	theirs.Labels = map[string]string{queuelab.TxLabel: "tx-someone-else"}
	c, calls := recordCalls(t, failFirstNamespaceRead(t, s, theirs))
	now, sleep := fakeClock(time.Unix(0, 0))
	res, err := deleteTargets(context.Background(), c, s, s.TxID, now, sleep, 60*time.Second)
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	for _, d := range deletesIn(*calls) {
		if d.Name == s.Namespace {
			t.Fatalf("issued a delete for %s %q, which carries another transaction's stamp", d.Kind, d.Name)
		}
	}
	if ns := residueFor(t, res.Residue, s.Namespace); ns.Absence != absenceForeign {
		t.Errorf("namespace reported as %s, want foreign", absenceName(ns.Absence))
	}
}
