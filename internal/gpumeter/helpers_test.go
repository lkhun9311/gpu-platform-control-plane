/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package gpumeter

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	clocktesting "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// t0 is a whole second, because the kubelet's timestamps are serialised at second precision.
var t0 = time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)

func at(sec int) time.Time { return t0.Add(time.Duration(sec) * time.Second) }

func mt(sec int) metav1.Time { return metav1.NewTime(at(sec)) }

func gpuContainer(name string, gpus int64) corev1.Container {
	c := corev1.Container{Name: name}
	if gpus > 0 {
		q := *resource.NewQuantity(gpus, resource.DecimalSI)
		c.Resources.Requests = corev1.ResourceList{DefaultResource: q}
		c.Resources.Limits = corev1.ResourceList{DefaultResource: q}
	}
	return c
}

func running(name string, startSec int) corev1.ContainerStatus {
	return corev1.ContainerStatus{Name: name, State: corev1.ContainerState{
		Running: &corev1.ContainerStateRunning{StartedAt: mt(startSec)}}}
}

func terminated(startSec, finishSec int) corev1.ContainerState {
	return corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
		StartedAt: mt(startSec), FinishedAt: mt(finishSec)}}
}

// gpuPod is a running pod with one container holding gpus devices since startSec.
func gpuPod(ns, name, uid string, gpus int64, startSec int) *corev1.Pod {
	return &corev1.Pod{
		Namespace: ns, Name: name, UID: types.UID(uid),
		Spec: corev1.PodSpec{Containers: []corev1.Container{gpuContainer("main", gpus)}},
		Status: corev1.PodStatus{
			Phase:             corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{running("main", startSec)},
		},
	}
}

// finish turns p into a Succeeded pod whose container ran [startSec, finishSec].
func finish(p *corev1.Pod, startSec, finishSec int) *corev1.Pod {
	p = p.DeepCopy()
	p.Status.Phase = corev1.PodSucceeded
	p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "main", State: terminated(startSec, finishSec)}}
	return p
}

func policy(name, tenant, ns string) *platformv1.GPUQuotaPolicy {
	return &platformv1.GPUQuotaPolicy{
		Name: name,
		Spec: platformv1.GPUQuotaPolicySpec{Tenant: tenant, TargetNamespace: ns},
	}
}

func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := platformv1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	return s
}

// rig is a meter over a fake apiserver, a fake clock and a ledger file in a temporary directory.
type rig struct {
	t      *testing.T
	path   string
	client client.Client
	clock  *clocktesting.FakePassiveClock
	store  *Store
	meter  *Meter
}

func newRig(t *testing.T, objs ...client.Object) *rig {
	t.Helper()
	r := &rig{
		t:      t,
		path:   filepath.Join(t.TempDir(), "gpu-meter.db"),
		client: fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(objs...).Build(),
		clock:  clocktesting.NewFakePassiveClock(at(0)),
	}
	r.open()
	return r
}

// open (re)opens the ledger and builds a fresh meter over it, as a restarted operator would.
func (r *rig) open() {
	r.t.Helper()
	s, err := Open(r.path, DefaultResource)
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { _ = s.Close() })
	r.store = s
	r.meter = &Meter{Reader: r.client, Store: s, Interval: 15 * time.Second, Clock: r.clock}
}

func (r *rig) pollAt(sec int) PollResult {
	r.t.Helper()
	r.clock.SetTime(at(sec))
	res, err := r.meter.Poll(context.Background())
	if err != nil {
		r.t.Fatalf("poll at %ds: %v", sec, err)
	}
	return res
}

func (r *rig) update(p *corev1.Pod) {
	r.t.Helper()
	// Pods have a status subresource, so only the status write carries the kubelet's fields.
	cur := &corev1.Pod{}
	if err := r.client.Get(context.Background(), client.ObjectKeyFromObject(p), cur); err != nil {
		r.t.Fatal(err)
	}
	p = p.DeepCopy()
	p.ResourceVersion = cur.ResourceVersion
	if err := r.client.Status().Update(context.Background(), p); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) intervals() []Interval {
	r.t.Helper()
	ivs, err := r.store.Intervals(context.Background(), at(0), at(1_000_000), "")
	if err != nil {
		r.t.Fatal(err)
	}
	return ivs
}

func (r *rig) usage(fromSec, toSec int) []Usage {
	r.t.Helper()
	ivs, err := r.store.Intervals(context.Background(), at(fromSec), at(toSec), "")
	if err != nil {
		r.t.Fatal(err)
	}
	us, err := Summarize(ivs, at(fromSec), at(toSec), r.clock.Now())
	if err != nil {
		r.t.Fatal(err)
	}
	return us
}

func usageOf(t *testing.T, us []Usage, a Attribution) Usage {
	t.Helper()
	for _, u := range us {
		if u.Attribution == a {
			return u
		}
	}
	t.Fatalf("no usage row for %+v in %+v", a, us)
	return Usage{}
}

// gs is n GPU-seconds.
func gs(n int64) GPUNanos { return GPUNanos(n * int64(time.Second)) }
