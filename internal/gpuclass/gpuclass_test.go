package gpuclass

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	kueuev1beta1 "sigs.k8s.io/kueue/apis/kueue/v1beta1"
	"sigs.k8s.io/yaml"
)

// shippedFlavors reads the flavors every harness and the EKS overlay apply.
func shippedFlavors(t *testing.T) []kueuev1beta1.ResourceFlavor {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "config", "kueue", "resourceflavor.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var out []kueuev1beta1.ResourceFlavor
	for doc := range strings.SplitSeq(string(raw), "\n---") {
		var rf kueuev1beta1.ResourceFlavor
		if err := yaml.UnmarshalStrict([]byte(doc), &rf); err != nil {
			t.Fatalf("parse a flavor: %v", err)
		}
		if rf.Kind != "ResourceFlavor" {
			t.Fatalf("resourceflavor.yaml holds a %q", rf.Kind)
		}
		out = append(out, rf)
	}
	return out
}

func wellFormed(class string) *kueuev1beta1.ResourceFlavor {
	rf := &kueuev1beta1.ResourceFlavor{}
	rf.Name = FlavorName(class)
	rf.Spec.NodeLabels = map[string]string{Key: class}
	rf.Spec.NodeTaints = []corev1.Taint{{Key: Key, Value: class, Effect: corev1.TaintEffectNoSchedule}}
	return rf
}

// Every shipped flavor but the plain one must place its Pods on its class and admit only jobs that name it.
// Taking the node labels or the taint out of one of them fails here.
func TestShippedFlavorsDefineTheirClass(t *testing.T) {
	var classes []string
	plain := 0
	for _, rf := range shippedFlavors(t) {
		if rf.Name == PlainFlavor {
			plain++
			if len(rf.Spec.NodeLabels)+len(rf.Spec.NodeTaints) != 0 {
				t.Errorf("flavor %s must stay empty: policies with one plain limit run on any node", rf.Name)
			}
			continue
		}
		class, err := Of(&rf)
		if err != nil {
			t.Errorf("flavor %s: %v", rf.Name, err)
			continue
		}
		if class == "" {
			t.Errorf("flavor %s defines no class", rf.Name)
		}
		classes = append(classes, class)
	}
	if plain != 1 {
		t.Errorf("want the plain flavor %s once, found %d", PlainFlavor, plain)
	}
	// The classes the samples and harnesses name.
	for _, want := range []string{"a10g", "l40s", "t4"} {
		if !slices.Contains(classes, want) {
			t.Errorf("no shipped flavor for class %s, have %v", want, classes)
		}
	}
}

func TestOf(t *testing.T) {
	noLabels := wellFormed("a10g")
	noLabels.Spec.NodeLabels = nil
	noTaint := wellFormed("a10g")
	noTaint.Spec.NodeTaints = nil
	softTaint := wellFormed("a10g")
	softTaint.Spec.NodeTaints[0].Effect = corev1.TaintEffectPreferNoSchedule
	otherTaint := wellFormed("a10g")
	otherTaint.Spec.NodeTaints[0].Value = "l40s"
	wrongName := wellFormed("a10g")
	wrongName.Name = "fast"
	tolerating := func(ts ...corev1.Toleration) *kueuev1beta1.ResourceFlavor {
		rf := wellFormed("a10g")
		rf.Spec.Tolerations = ts
		return rf
	}
	namedOnly := &kueuev1beta1.ResourceFlavor{}
	namedOnly.Name = FlavorName("a10g")
	plain := &kueuev1beta1.ResourceFlavor{}
	plain.Name = PlainFlavor
	foreign := &kueuev1beta1.ResourceFlavor{}
	foreign.Name = "spot"
	foreign.Spec.NodeLabels = map[string]string{"capacity": "spot"}

	cases := map[string]struct {
		rf      *kueuev1beta1.ResourceFlavor
		class   string
		wantErr string
	}{
		"well formed":                   {wellFormed("a10g"), "a10g", ""},
		"plain flavor is not a class":   {plain, "", ""},
		"another flavor is not a class": {foreign, "", ""},
		"labels taken out":              {noLabels, "", "nodeLabels"},
		"taint taken out":               {noTaint, "", "nodeTaints"},
		"taint that Kueue ignores":      {softTaint, "", "nodeTaints"},
		"taint of another class":        {otherTaint, "", "nodeTaints"},
		"name of another class":         {wrongName, "", "must be named"},
		"class name and empty spec":     {namedOnly, "", "nodeLabels"},
		"its own taint tolerated":       {tolerating(Toleration("a10g")), "", "spec.tolerations"},
		"every taint tolerated":         {tolerating(corev1.Toleration{Operator: corev1.TolerationOpExists}), "", "spec.tolerations"},
		"every class tolerated":         {tolerating(corev1.Toleration{Key: Key, Operator: corev1.TolerationOpExists}), "", "spec.tolerations"},
		"another taint tolerated":       {tolerating(corev1.Toleration{Key: "spot", Operator: corev1.TolerationOpExists}), "a10g", ""},
		"another class tolerated":       {tolerating(Toleration("l40s")), "a10g", ""},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			class, err := Of(tc.rf)
			if tc.wantErr == "" {
				if err != nil || class != tc.class {
					t.Fatalf("Of = %q, %v; want %q", class, err, tc.class)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Of = %q, %v; want an error naming %q", class, err, tc.wantErr)
			}
		})
	}
}

func TestKnownListsWellFormedClassesSorted(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := kueuev1beta1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	broken := wellFormed("t4")
	broken.Spec.NodeLabels = nil
	plain := &kueuev1beta1.ResourceFlavor{}
	plain.Name = PlainFlavor
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(wellFormed("l40s"), wellFormed("a10g"), broken, plain).Build()
	got, err := Known(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"a10g", "l40s"}; !slices.Equal(got, want) {
		t.Fatalf("Known = %v, want %v", got, want)
	}
}

// The toleration must be one Kueue accepts for the taint Of demands, or a job could name a class and fit no flavor.
func TestTolerationToleratesTheClassTaintOnly(t *testing.T) {
	tol := Toleration("a10g")
	own := wellFormed("a10g").Spec.NodeTaints[0]
	other := wellFormed("l40s").Spec.NodeTaints[0]
	if !tol.ToleratesTaint(klog.Background(), &own, false) {
		t.Errorf("%+v does not tolerate its own class taint %+v", tol, own)
	}
	if tol.ToleratesTaint(klog.Background(), &other, false) {
		t.Errorf("%+v tolerates another class's taint %+v", tol, other)
	}
}
