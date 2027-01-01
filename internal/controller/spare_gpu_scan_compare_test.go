package controller

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/gpumeter"
)

// podReadMeter counts the cluster-wide reads of Pods that pass through it and the bytes of their answers.
type podReadMeter struct {
	next         http.RoundTripper
	calls, bytes atomic.Int64
}

func (m *podReadMeter) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := m.next.RoundTrip(req)
	if err != nil || req.Method != http.MethodGet || req.URL.Path != "/api/v1/pods" {
		return resp, err
	}
	m.calls.Add(1)
	resp.Body = &meteredBody{ReadCloser: resp.Body, bytes: &m.bytes}
	return resp, nil
}

type meteredBody struct {
	io.ReadCloser
	bytes *atomic.Int64
}

func (b *meteredBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.bytes.Add(int64(n))
	return n, err
}

func (m *podReadMeter) take() (calls, bytes int64) { return m.calls.Swap(0), m.bytes.Swap(0) }

// requestedByPagedScan is the other way to learn every node's requested GPUs: one paged read of all unfinished Pods.
// It exists only to be measured against the read per node that the controller makes.
func requestedByPagedScan(ctx context.Context, c client.Reader, page int64) (map[string]int64, int, error) {
	used, pods, cont := map[string]int64{}, 0, ""
	unfinished := fields.AndSelectors(fields.OneTermNotEqualSelector("status.phase", string(corev1.PodSucceeded)),
		fields.OneTermNotEqualSelector("status.phase", string(corev1.PodFailed)))
	for {
		var list corev1.PodList
		if err := c.List(ctx, &list, client.MatchingFieldsSelector{Selector: unfinished}, client.Limit(page), client.Continue(cont)); err != nil {
			return nil, 0, err
		}
		pods += len(list.Items)
		for i := range list.Items {
			used[list.Items[i].Spec.NodeName] += gpumeter.EffectiveGPURequest(&list.Items[i], nvidiaGPUResource)
		}
		if cont = list.Continue; cont == "" {
			return used, pods, nil
		}
	}
}

// TestReadPerNodeAgainstOnePagedScan measures, on a real API server, the two ways one poll can learn the GPUs
// requested on every GPU node: a read of each GPU node's Pods, which the controller makes, and one paged read of
// every unfinished Pod in the cluster.
//
// It reports calls, Pods returned and bytes of the answers for a fleet where most nodes carry GPUs and for one
// where few do, and checks that both ways find the same requests.
// The fleets are small and made up, so the figures say how each way grows and not what a real cluster costs.
// It fails without envtest's binaries, because a skipped measurement reads as one that was taken.
func TestReadPerNodeAgainstOnePagedScan(t *testing.T) {
	assets := os.Getenv("KUBEBUILDER_ASSETS")
	if assets == "" {
		assets = getFirstFoundEnvTestBinaryDir()
	}
	if _, err := os.Stat(filepath.Join(assets, "kube-apiserver")); err != nil {
		t.Fatalf("no envtest binaries at %q (set KUBEBUILDER_ASSETS or run make setup-envtest): %v", assets, err)
	}
	env := &envtest.Environment{BinaryAssetsDirectory: assets}
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("start envtest: %v", err)
	}
	t.Cleanup(func() { _ = env.Stop() })
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	fast := rest.CopyConfig(cfg)
	fast.QPS, fast.Burst = 2000, 4000
	writer, err := client.New(fast, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	meter := &podReadMeter{}
	metered := rest.CopyConfig(fast)
	metered.Wrap(func(rt http.RoundTripper) http.RoundTripper {
		meter.next = rt
		return meter
	})
	reader, err := client.New(metered, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if err := writer.Create(ctx, &corev1.Namespace{Name: "fleet"}); err != nil {
		t.Fatal(err)
	}
	var made sync.WaitGroup
	slots := make(chan struct{}, 16)
	create := func(o client.Object) {
		slots <- struct{}{}
		made.Go(func() {
			defer func() { <-slots }()
			if err := writer.Create(ctx, o); err != nil {
				t.Errorf("create %T %s: %v", o, o.GetName(), err)
			}
		})
	}
	pod := func(node, name string, gpus int64) {
		p := &corev1.Pod{Name: name, Namespace: "fleet", Spec: corev1.PodSpec{NodeName: node,
			Containers: []corev1.Container{{Name: "c", Image: "example/c:1"}}}}
		if gpus > 0 {
			q := corev1.ResourceList{nvidiaGPUResource: *resource.NewQuantity(gpus, resource.DecimalSI)}
			p.Spec.Containers[0].Resources = corev1.ResourceRequirements{Requests: q, Limits: q}
		}
		create(p)
	}
	// Ten nodes without a GPU carry thirty Pods each, in both fleets.
	for n := range 10 {
		for i := range 30 {
			pod(fmt.Sprintf("cpu-%02d", n), fmt.Sprintf("work-%02d-%02d", n, i), 0)
		}
	}
	gpuNodes := 0
	grow := func(to int) {
		for ; gpuNodes < to; gpuNodes++ {
			name := fmt.Sprintf("gpu-%02d", gpuNodes)
			pod(name, "holder-"+name, 1)
			pod(name, "cni-"+name, 0)
			pod(name, "exporter-"+name, 0)
		}
		made.Wait()
	}
	r := &InferenceDeploymentReconciler{Client: reader, APIReader: reader}
	for _, fleet := range []struct {
		name string
		gpus int
	}{{"2 GPU nodes and 300 Pods elsewhere", 2}, {"20 GPU nodes and 300 Pods elsewhere", 20}, {"200 GPU nodes and 300 Pods elsewhere", 200}} {
		grow(fleet.gpus)
		if t.Failed() {
			t.FailNow()
		}
		meter.take()
		perNode, perNodePods := map[string]int64{}, 0
		for n := range fleet.gpus {
			name := fmt.Sprintf("gpu-%02d", n)
			var list corev1.PodList
			if err := reader.List(ctx, &list, client.MatchingFields{"spec.nodeName": name}); err != nil {
				t.Fatal(err)
			}
			perNodePods += len(list.Items)
			if perNode[name], err = r.gpuRequestedOn(ctx, name); err != nil {
				t.Fatal(err)
			}
		}
		calls, bytes := meter.take()
		// Each node was read twice above, once to count its Pods and once by the controller's own function.
		calls, bytes = calls/2, bytes/2
		paged, pagedPods, err := requestedByPagedScan(ctx, reader, 500)
		if err != nil {
			t.Fatal(err)
		}
		pagedCalls, pagedBytes := meter.take()
		for name, used := range perNode {
			if paged[name] != used || used != 1 {
				t.Errorf("%s: node %s has %d requested by its own read and %d by the paged scan, want 1 and 1", fleet.name, name, used, paged[name])
			}
		}
		t.Logf("COMPARE | %s | a read per GPU node: %d calls, %d pods, %d bytes | one paged scan: %d calls, %d pods, %d bytes",
			fleet.name, calls, perNodePods, bytes, pagedCalls, pagedPods, pagedBytes)
	}
}
