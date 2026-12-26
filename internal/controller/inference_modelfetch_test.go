package controller

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

const (
	fetchImage  = "registry.example/model-fetch:1"
	fetchURI    = "s3://models/serve-a/chat/r1"
	fetchDigest = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
)

// fetched makes a deployment ask the platform for its model.
func fetched(infd *platformv1.InferenceDeployment) *platformv1.InferenceDeployment {
	infd.Spec.Model.StorageURI, infd.Spec.Model.ManifestSHA256 = fetchURI, fetchDigest
	return infd
}

func genericInfD() *platformv1.InferenceDeployment {
	return &platformv1.InferenceDeployment{Name: "chat", Namespace: "serve-a", Spec: platformv1.InferenceDeploymentSpec{
		Model: platformv1.InferenceModel{Name: "chat", StorageURI: "hf://org/model"}, Image: "tenant.example/engine:1", Replicas: 1, Port: 8080}}
}

func renderFetch(infd *platformv1.InferenceDeployment, onto *appsv1.Deployment) *appsv1.Deployment {
	r := &InferenceDeploymentReconciler{ModelFetchImage: fetchImage}
	r.mutateDeployment(infd, onto, "", engineCache{})
	return onto
}

// The tenant names the engine's image, so whatever its container can read is the tenant's.
// Mutations that turn this red: give the engine the init container's envFrom, mount the token into it, drop ReadOnly, take the downloader's image from the spec, and leave the digest out of its arguments.
func TestOnlyTheInitContainerHoldsTheStoreCredential(t *testing.T) {
	for name, infd := range map[string]*platformv1.InferenceDeployment{
		"generic": fetched(genericInfD()),
		"vllm":    fetched(engineInfD(platformv1.AdmissionModeOff)),
	} {
		t.Run(name, func(t *testing.T) {
			pod := renderFetch(infd, &appsv1.Deployment{}).Spec.Template.Spec
			if pod.ServiceAccountName != modelReaderName || pod.AutomountServiceAccountToken == nil || *pod.AutomountServiceAccountToken {
				t.Errorf("the Pod runs as %q with automount %v, want %s and no token of its own", pod.ServiceAccountName, pod.AutomountServiceAccountToken, modelReaderName)
			}
			if len(pod.InitContainers) != 1 || len(pod.Containers) != 1 {
				t.Fatalf("%d init containers and %d containers, want one of each", len(pod.InitContainers), len(pod.Containers))
			}
			init, engine := pod.InitContainers[0], pod.Containers[0]
			if init.Image != fetchImage || engine.Image != infd.Spec.Image {
				t.Errorf("the downloader runs %q and the engine %q", init.Image, engine.Image)
			}
			if want := []string{"--uri=" + fetchURI, "--manifest-sha256=" + fetchDigest, "--dir=" + modelDir}; !slices.Equal(init.Args, want) {
				t.Errorf("downloader arguments %q, want %q", init.Args, want)
			}
			if len(init.EnvFrom) != 1 || init.EnvFrom[0].SecretRef == nil || init.EnvFrom[0].SecretRef.Name != modelReaderName ||
				(init.EnvFrom[0].SecretRef.Optional != nil && *init.EnvFrom[0].SecretRef.Optional) {
				t.Errorf("the downloader's credential is %+v, want the required Secret %s", init.EnvFrom, modelReaderName)
			}

			// Every volume that can carry a credential, found by what it is and not by its name.
			secret := map[string]bool{}
			for _, v := range pod.Volumes {
				if v.Secret != nil || v.Projected != nil {
					secret[v.Name] = true
				}
			}
			if len(secret) != 1 {
				t.Errorf("%d volumes carry a credential, want the one token", len(secret))
			}
			held := 0
			for _, m := range init.VolumeMounts {
				if secret[m.Name] {
					held++
				}
			}
			if held != 1 {
				t.Errorf("the downloader mounts %d tokens, want 1", held)
			}
			for _, m := range engine.VolumeMounts {
				if secret[m.Name] {
					t.Errorf("the engine mounts the credential volume %s", m.Name)
				}
			}
			if len(engine.EnvFrom) != 0 || len(engine.Env) != 0 {
				t.Errorf("the engine is handed variables: %+v %+v", engine.EnvFrom, engine.Env)
			}
			i := slices.IndexFunc(engine.VolumeMounts, func(m corev1.VolumeMount) bool { return m.MountPath == modelDir })
			if i < 0 || !engine.VolumeMounts[i].ReadOnly {
				t.Fatalf("the engine's mounts are %+v, want %s read-only", engine.VolumeMounts, modelDir)
			}
			if !slices.ContainsFunc(init.VolumeMounts, func(m corev1.VolumeMount) bool {
				return m.Name == engine.VolumeMounts[i].Name && m.MountPath == modelDir && !m.ReadOnly
			}) {
				t.Errorf("the downloader does not write the volume the engine reads: %+v", init.VolumeMounts)
			}

			// The ServiceAccount can be annotated after this template was made, and its later Pods would hand the engine a token.
			if got := renderFetch(infd, &appsv1.Deployment{}).Spec.Template.Annotations["eks.amazonaws.com/skip-containers"]; got != engine.Name {
				t.Errorf("EKS is told to skip %q, want the engine", got)
			}

			// The engine is pointed at the files, and at nothing it would have to fetch.
			args := strings.Join(engine.Args, " ")
			if !slices.Contains(engine.Args, modelDir) || strings.Contains(args, "s3://") || strings.Contains(args, "revision") {
				t.Errorf("the engine's arguments are %q, want %s with no address and no revision", engine.Args, modelDir)
			}
		})
	}
}

// The token's audience is what keeps it from being a credential for this cluster's API.
func TestTheProjectedTokenIsForTheTokenServiceAlone(t *testing.T) {
	pod := renderFetch(fetched(genericInfD()), &appsv1.Deployment{}).Spec.Template.Spec
	for _, v := range pod.Volumes {
		if v.Projected == nil {
			continue
		}
		if len(v.Projected.Sources) != 1 || v.Projected.Sources[0].ServiceAccountToken == nil ||
			v.Projected.Sources[0].ServiceAccountToken.Audience != "sts.amazonaws.com" {
			t.Fatalf("projected sources %+v, want one token for sts.amazonaws.com", v.Projected.Sources)
		}
		return
	}
	t.Fatal("no projected token")
}

// A deployment that stops asking for the download keeps nothing of it, and one that never asked is not touched.
// Mutation that turns this red: return early when nothing is asked for.
func TestLeavingTheStoreTakesTheReaderAway(t *testing.T) {
	for name, make := range map[string]func() *platformv1.InferenceDeployment{
		"generic": genericInfD, "vllm": func() *platformv1.InferenceDeployment { return engineInfD(platformv1.AdmissionModeOff) },
	} {
		want := renderFetch(make(), &appsv1.Deployment{})
		got := renderFetch(make(), renderFetch(fetched(make()), &appsv1.Deployment{}))
		a, _ := json.Marshal(want.Spec.Template)
		b, _ := json.Marshal(got.Spec.Template)
		if string(a) != string(b) {
			t.Errorf("%s: after the store\n%s\nwant\n%s", name, b, a)
		}
	}
	// An identity this controller did not set is someone else's to keep.
	dep := &appsv1.Deployment{}
	dep.Spec.Template.Spec.ServiceAccountName = "somebody"
	if renderFetch(genericInfD(), dep); dep.Spec.Template.Spec.ServiceAccountName != "somebody" {
		t.Error("an identity the controller never set was taken off")
	}
}

type fetchWorld struct {
	t *testing.T
	c client.Client
	r *InferenceDeploymentReconciler
}

func newFetchWorld(t *testing.T, image string, objs ...client.Object) fetchWorld {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := platformv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&platformv1.InferenceDeployment{}, &appsv1.Deployment{}, &corev1.Pod{}).
		WithObjects(append(objs, fetched(genericInfD()), &corev1.Namespace{Name: "serve-a"})...).Build()
	return fetchWorld{t, c, &InferenceDeploymentReconciler{Client: c, Scheme: scheme, ModelFetchImage: image}}
}

// look reconciles once and returns the phase, the Available condition and when the controller looks again.
func (w fetchWorld) look() (string, metav1.Condition, time.Duration) {
	w.t.Helper()
	key := types.NamespacedName{Namespace: "serve-a", Name: "chat"}
	res, err := w.r.Reconcile(w.t.Context(), reconcile.Request{NamespacedName: key})
	if err != nil {
		w.t.Fatal(err)
	}
	var infd platformv1.InferenceDeployment
	if err := w.c.Get(w.t.Context(), key, &infd); err != nil {
		w.t.Fatal(err)
	}
	cond := meta.FindStatusCondition(infd.Status.Conditions, infdCondAvailable)
	if cond == nil {
		w.t.Fatal("no Available condition")
	}
	return infd.Status.Phase, *cond, res.RequeueAfter
}

// replicaSet makes the ReplicaSet the Deployment controller would for the template as it is stored now.
func (w fetchWorld) replicaSet(name string) *appsv1.ReplicaSet {
	w.t.Helper()
	var dep appsv1.Deployment
	if err := w.c.Get(w.t.Context(), types.NamespacedName{Namespace: "serve-a", Name: "chat"}, &dep); err != nil {
		w.t.Fatal(err)
	}
	rs := &appsv1.ReplicaSet{Name: name, Namespace: "serve-a", UID: types.UID(name), Labels: dep.Spec.Template.Labels,
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(&dep, appsv1.SchemeGroupVersion.WithKind("Deployment"))},
		Spec:            appsv1.ReplicaSetSpec{Template: *dep.Spec.Template.DeepCopy()}}
	rs.Spec.Template.Labels[appsv1.DefaultDeploymentUniqueLabelKey] = name
	if err := w.c.Create(w.t.Context(), rs); err != nil {
		w.t.Fatal(err)
	}
	return rs
}

// pod stores an engine Pod of a ReplicaSet with these init container statuses.
func (w fetchWorld) pod(rs *appsv1.ReplicaSet, name string, age time.Duration, st ...corev1.ContainerStatus) {
	w.t.Helper()
	p := &corev1.Pod{Name: name, Namespace: "serve-a", Labels: infdLabels(genericInfD()),
		OwnerReferences:   []metav1.OwnerReference{*metav1.NewControllerRef(rs, appsv1.SchemeGroupVersion.WithKind("ReplicaSet"))},
		CreationTimestamp: metav1.NewTime(time.Now().Add(-age).Truncate(time.Second)), Status: corev1.PodStatus{InitContainerStatuses: st}}
	if err := w.c.Create(w.t.Context(), p); err != nil {
		w.t.Fatal(err)
	}
}

func fetchStatus(state, last corev1.ContainerState, restarts int32) corev1.ContainerStatus {
	return corev1.ContainerStatus{Name: modelFetchName, State: state, LastTerminationState: last, RestartCount: restarts}
}

func ended(code int32, msg string) corev1.ContainerState {
	return corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: code, Message: msg}}
}

// What cannot work is said on the object, and no Pod is made that would hang or hand the token to the engine.
// Mutations that turn this red: drop any one of the three checks.
func TestADownloadThatCannotWorkIsRefusedBeforeAPod(t *testing.T) {
	reader := func(annotations map[string]string) *corev1.ServiceAccount {
		return &corev1.ServiceAccount{Name: modelReaderName, Namespace: "serve-a", Annotations: annotations}
	}
	for name, tc := range map[string]struct {
		image  string
		objs   []client.Object
		reason string
	}{
		"no downloader image": {"", []client.Object{reader(nil)}, "ModelFetchUnavailable"},
		"no reader":           {fetchImage, nil, "ModelReaderMissing"},
		"a reader whose token goes to every container": {fetchImage,
			[]client.Object{reader(map[string]string{"eks.amazonaws.com/role-arn": "arn:aws:iam::<account>:role/x"})}, "ModelReaderExposed"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newFetchWorld(t, tc.image, tc.objs...)
			phase, cond, again := w.look()
			if phase != infdPhaseDegraded || cond.Status != metav1.ConditionFalse || cond.Reason != tc.reason || cond.Message == "" || again <= 0 {
				t.Errorf("phase %s, condition %+v, again in %s; want Degraded with %s and another look", phase, cond, again, tc.reason)
			}
			err := w.c.Get(t.Context(), types.NamespacedName{Namespace: "serve-a", Name: "chat"}, &appsv1.Deployment{})
			if !apierrors.IsNotFound(err) {
				t.Errorf("a Deployment was rendered (err %v)", err)
			}
		})
	}
	w := newFetchWorld(t, fetchImage, reader(nil))
	if _, cond, again := w.look(); cond.Reason != infdReasonRollout || again <= 0 {
		t.Errorf("condition %+v, again in %s; want a rollout that is looked at again, because a failing init container changes no Deployment", cond, again)
	}
}

// phase is Degraded only for what the platform will not mend by itself, because Degraded ends a release's watch as failed.
// Mutations that turn this red: read the oldest Pod, read any container's end, take exit 1 for a refusal, forget the last end while the next try runs, and call the first failure Degraded.
func TestTheStoresAnswerIsOnTheObject(t *testing.T) {
	const refusal = "the store answered 403 AccessDenied for " + fetchURI + "/SHA256SUMS"
	waiting := func(reason, msg string) corev1.ContainerState {
		return corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason, Message: msg}}
	}
	running, none := corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}, corev1.ContainerState{}
	backoff := waiting("CrashLoopBackOff", "")
	mesh := fetchStatus(ended(3, refusal), none, 0)
	mesh.Name = "mesh"
	for name, tc := range map[string]struct {
		older, newest   *corev1.ContainerStatus
		reason, message string
		phase           string
	}{
		"refused":                           {nil, new(fetchStatus(ended(3, refusal), none, 0)), "ModelFetchRefused", refusal, infdPhaseDegraded},
		"refused, waiting for its next try": {nil, new(fetchStatus(backoff, ended(3, refusal), 1)), "ModelFetchRefused", refusal, infdPhaseDegraded},
		"refused, trying again":             {nil, new(fetchStatus(running, ended(3, refusal), 1)), "ModelFetchRefused", refusal, infdPhaseDegraded},
		"failed once":                       {nil, new(fetchStatus(ended(1, "the store answered 503"), none, 0)), "ModelFetchFailed", "503", infdPhasePending},
		"failed three times":                {nil, new(fetchStatus(backoff, ended(1, "the digest differs"), 2)), "ModelFetchFailed", "the digest differs", infdPhaseDegraded},
		"killed without a word":             {nil, new(fetchStatus(ended(137, ""), none, 0)), "ModelFetchFailed", "137", infdPhasePending},
		"no Secret":                         {nil, new(fetchStatus(waiting("CreateContainerConfigError", `secret "model-reader" not found`), none, 0)), "ModelFetchFailed", `secret "model-reader" not found`, infdPhasePending},
		"no image":                          {nil, new(fetchStatus(waiting("ImagePullBackOff", "pull"), none, 0)), "ModelFetchFailed", "ImagePullBackOff", infdPhasePending},
		"downloading":                       {nil, new(fetchStatus(running, none, 0)), infdReasonRollout, "", infdPhasePending},
		"downloaded at the second try":      {nil, new(fetchStatus(ended(0, ""), ended(3, refusal), 1)), infdReasonRollout, "", infdPhasePending},
		"another init container":            {nil, new(mesh), infdReasonRollout, "", infdPhasePending},
		"an older Pod was refused":          {new(fetchStatus(ended(3, refusal), none, 0)), new(fetchStatus(running, none, 0)), infdReasonRollout, "", infdPhasePending},
	} {
		t.Run(name, func(t *testing.T) {
			w := newFetchWorld(t, fetchImage, &corev1.ServiceAccount{Name: modelReaderName, Namespace: "serve-a"})
			w.look()
			rs := w.replicaSet("rs")
			if tc.older != nil {
				w.pod(rs, "a", time.Hour, *tc.older)
			}
			w.pod(rs, "b", 0, *tc.newest)
			phase, cond, again := w.look()
			if cond.Status != metav1.ConditionFalse || cond.Reason != tc.reason || !strings.Contains(cond.Message, tc.message) || again <= 0 {
				t.Errorf("condition %+v, again in %s; want %s with %q", cond, again, tc.reason, tc.message)
			}
			if phase != tc.phase {
				t.Errorf("phase %s, want %s", phase, tc.phase)
			}
		})
	}
}

// The old Pod is the newest one there is until the Deployment controller has made the next, so its failure is no answer to the corrected spec.
// Mutations that turn this red: read any ReplicaSet's Pods, and compare nothing but the owner.
func TestAFailureIsTheAnswerToTheSpecItRanFor(t *testing.T) {
	refused := fetchStatus(ended(3, "no"), corev1.ContainerState{}, 0)
	for name, correct := range map[string]func(*platformv1.InferenceDeployment){
		"the address":        func(d *platformv1.InferenceDeployment) { d.Spec.Model.StorageURI = "s3://models/serve-a/chat/r2" },
		"the digest":         func(d *platformv1.InferenceDeployment) { d.Spec.Model.ManifestSHA256 = strings.Repeat("b", 64) },
		"the engine's image": func(d *platformv1.InferenceDeployment) { d.Spec.Image = "tenant.example/engine:2" },
	} {
		t.Run(name, func(t *testing.T) {
			w := newFetchWorld(t, fetchImage, &corev1.ServiceAccount{Name: modelReaderName, Namespace: "serve-a"})
			w.look()
			w.pod(w.replicaSet("old"), "old", time.Minute, refused)
			// A Pod that only carries the labels is nobody's answer.
			w.pod(&appsv1.ReplicaSet{Name: "foreign", UID: "foreign"}, "stray", 0, fetchStatus(ended(1, "stray"), corev1.ContainerState{}, 9))
			if _, cond, _ := w.look(); cond.Reason != "ModelFetchRefused" {
				t.Errorf("reason %s before the correction, want ModelFetchRefused", cond.Reason)
			}
			var infd platformv1.InferenceDeployment
			if err := w.c.Get(t.Context(), types.NamespacedName{Namespace: "serve-a", Name: "chat"}, &infd); err != nil {
				t.Fatal(err)
			}
			correct(&infd)
			if err := w.c.Update(t.Context(), &infd); err != nil {
				t.Fatal(err)
			}
			for _, when := range []string{"before the next ReplicaSet", "before its first Pod"} {
				if phase, cond, again := w.look(); phase == infdPhaseDegraded || cond.Reason != infdReasonRollout || again <= 0 {
					t.Errorf("%s: phase %s with %s, again in %s; the old Pod's failure is reported for the corrected spec", when, phase, cond.Reason, again)
				}
				if when == "before the next ReplicaSet" {
					w.replicaSet("new")
				}
			}
		})
	}
}

// Mutation that turns this red: call every failed download Degraded.
func TestAFailedDownloadDoesNotDegradeTheEngineItWouldReplace(t *testing.T) {
	w := newFetchWorld(t, fetchImage, &corev1.ServiceAccount{Name: modelReaderName, Namespace: "serve-a"})
	w.look()
	w.pod(w.replicaSet("rs"), "new", 0, fetchStatus(ended(3, "no"), corev1.ContainerState{}, 0))
	var dep appsv1.Deployment
	if err := w.c.Get(t.Context(), types.NamespacedName{Namespace: "serve-a", Name: "chat"}, &dep); err != nil {
		t.Fatal(err)
	}
	dep.Status = appsv1.DeploymentStatus{ObservedGeneration: dep.Generation, Replicas: 2, ReadyReplicas: 1}
	if err := w.c.Status().Update(t.Context(), &dep); err != nil {
		t.Fatal(err)
	}
	if phase, cond, _ := w.look(); phase != infdPhaseProgressing || cond.Reason != "ModelFetchRefused" {
		t.Errorf("phase %s with %s, want Progressing with ModelFetchRefused", phase, cond.Reason)
	}
}
