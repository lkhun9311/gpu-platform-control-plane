package v1

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// gpuPod builds a Pod asking for n devices, with whatever owner and annotations the spec needs.
func gpuPod(n int64, mutate func(*corev1.Pod)) *corev1.Pod {
	p := &corev1.Pod{
		Name: "p1", Namespace: "team-a",
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name:  "trainer",
				Image: "trainer:v1",
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{gpuResource: *resource.NewQuantity(n, resource.DecimalSI)},
				},
			}},
		},
	}
	if mutate != nil {
		mutate(p)
	}
	return p
}

// ownedBy attaches a controlling Job ownerReference, as the Job controller does.
func ownedBy(name string) func(*corev1.Pod) {
	return func(p *corev1.Pod) {
		yes := true
		p.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: batchv1.SchemeGroupVersion.String(), Kind: "Job",
			Name: name, UID: "job-uid", Controller: &yes,
		}}
	}
}

func gpuValidator(t *testing.T, objs ...client.Object) *GPUPodValidator {
	t.Helper()
	return &GPUPodValidator{
		// testScheme rather than scheme.Scheme: the guard reads GPUQuotaPolicy to decide whether this
		// namespace is metered by Kueue or by a ResourceQuota, and a fake client whose scheme does not know
		// the type cannot hold one.
		// Widening the scheme changes nothing for the tests that pass only built-ins.
		Reader:  fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(objs...).Build(),
		decoder: admission.NewDecoder(scheme.Scheme),
	}
}

// ask puts a Pod through the handler as `user` would.
//
// The user is a parameter and not a constant because it is the only thing in an admission request a tenant
// cannot forge, and every decision below turns on it.
func ask(t *testing.T, v *GPUPodValidator, user string, pod *corev1.Pod) admission.Response {
	t.Helper()
	raw, err := json.Marshal(pod)
	if err != nil {
		t.Fatalf("marshal pod: %v", err)
	}
	return v.Handle(context.Background(), admission.Request{
		Operation: admissionv1.Create,
		UserInfo:  authenticationv1.UserInfo{Username: user},
		Object:    runtime.RawExtension{Raw: raw},
	})
}

// tenantUser is an ordinary namespace-scoped identity: it can create Pods and Jobs and nothing else.
const tenantUser = "system:serviceaccount:team-a:default"

func queuedJob(name, queue string) *batchv1.Job {
	j := &batchv1.Job{Name: name, Namespace: "team-a"}
	if queue != "" {
		j.Labels = map[string]string{kueueQueueLabel: queue}
	}
	return j
}

// The bypass itself, demonstrated on a live cluster before this guard existed: a Pod asking for two devices
// in a governed namespace, owned by nothing, was created and Running with no Kueue Workload anywhere.
func TestABareGPUPodIsRefused(t *testing.T) {
	v := gpuValidator(t)
	res := ask(t, v, tenantUser, gpuPod(2, nil))
	if res.Allowed {
		t.Fatal("a Pod took two devices without belonging to any queue")
	}
	for _, want := range []string{"MLTrainingJob", kueueQueueLabel} {
		if !strings.Contains(res.Result.Message, want) {
			t.Fatalf("the refusal does not mention %q, so it names a rule without a remedy: %s", want, res.Result.Message)
		}
	}
}

// The bypass the FIRST version of this guard did not close, found by attacking it rather than by reasoning
// about it: a tenant writes an ownerReference naming a real, queued Job, and the guard reads it as evidence.
//
// ownerReferences are supplied by whoever creates the object and Kubernetes does not check that the named
// owner had anything to do with it.
// One kubectl apply obtained two devices.
//
// Mutation that turns this red: drop the requester check and trust the ownerReference again.
func TestAForgedOwnerReferenceIsRefused(t *testing.T) {
	v := gpuValidator(t, queuedJob("train-1", "team-a-queue"))
	res := ask(t, v, tenantUser, gpuPod(2, ownedBy("train-1")))
	if res.Allowed {
		t.Fatal("a tenant obtained devices by naming a queued Job it did not create")
	}
	if !strings.Contains(res.Result.Message, tenantUser) {
		t.Fatalf("the refusal does not name who asked, which is the whole basis of the decision: %s",
			res.Result.Message)
	}
}

// The same Pod, presented by the Job controller, is the legitimate path.
//
// This is also the case a Pod-level label check would have broken: BuildJob puts the queue label on the JOB,
// and the Job controller creates Pods from spec.template, which carries no such label.
//
// Mutation that turns this red: look for the label on the Pod instead of on its owner.
func TestAPodFromAQueuedJobIsAdmitted(t *testing.T) {
	v := gpuValidator(t, queuedJob("train-1", "team-a-queue"))
	res := ask(t, v, jobControllerUser, gpuPod(1, ownedBy("train-1")))
	if !res.Allowed {
		t.Fatalf("refused a Pod the Job controller created for a queued Job: %s", res.Result.Message)
	}
	if len(res.Warnings) != 0 {
		t.Fatalf("an ordinary training Pod produced warnings: %v", res.Warnings)
	}
}

// A Job with no queue label is not on the quota path either, however it was created.
func TestAPodFromAnUnqueuedJobIsRefused(t *testing.T) {
	v := gpuValidator(t, queuedJob("raw-1", ""))
	if ask(t, v, jobControllerUser, gpuPod(1, ownedBy("raw-1"))).Allowed {
		t.Fatal("a Job outside every queue was allowed to take a device through its Pod")
	}
}

// Even from the Job controller, an owner that does not exist is not evidence.
func TestAPodNamingAJobThatDoesNotExistIsRefused(t *testing.T) {
	v := gpuValidator(t)
	if ask(t, v, jobControllerUser, gpuPod(1, ownedBy("ghost"))).Allowed {
		t.Fatal("a Pod was admitted on an ownerReference to a Job nobody could find")
	}
}

// Pods with no device request are the overwhelming majority and must not pay for this guard, nor be able to
// fail it — including ones a tenant creates directly.
func TestAPodWithNoDeviceRequestIsUntouched(t *testing.T) {
	v := gpuValidator(t)
	res := ask(t, v, tenantUser, gpuPod(0, func(p *corev1.Pod) {
		p.Spec.Containers[0].Resources.Limits = corev1.ResourceList{}
	}))
	if !res.Allowed {
		t.Fatalf("a Pod asking for no device was refused: %s", res.Result.Message)
	}
}

// exemptAnnotation is the annotation that used to admit a device outside every budget; see the comment where
// its constant was in gpupod_webhook.go.
// Spelled out here because nothing in the guard names it any more.
const exemptAnnotation = "platform.lkhun9311.github.io/quota-exempt"

// A tenant annotating its own Pod was always refused, and still is.
//
// Mutation that turns this red: admit a Pod that carries the annotation, whoever sets it.
func TestATenantCannotExemptItself(t *testing.T) {
	v := gpuValidator(t)
	res := ask(t, v, tenantUser, gpuPod(4, func(p *corev1.Pod) {
		p.Annotations = map[string]string{exemptAnnotation: "please"}
	}))
	if res.Allowed {
		t.Fatal("a tenant annotated its way out of the budget")
	}
}

// The bypass the exemption left open: a tenant puts the annotation in a Deployment's Pod template, and the
// ReplicaSet controller, a kube-system service account, creates the Pod carrying it.
// The guard used to admit that Pod outside every budget; this namespace has neither a queue the Pod is in
// nor a ResourceQuota.
//
// Mutation that turns this red: restore the exemption for kube-system service accounts.
func TestAControllerCannotCarryATemplatesExemption(t *testing.T) {
	v := gpuValidator(t)
	for _, controller := range []string{
		"system:serviceaccount:kube-system:replicaset-controller",
		"system:serviceaccount:kube-system:daemon-set-controller",
		"system:serviceaccount:kube-system:statefulset-controller",
	} {
		res := ask(t, v, controller, gpuPod(4, func(p *corev1.Pod) {
			p.Annotations = map[string]string{exemptAnnotation: "device-plugin"}
		}))
		if res.Allowed {
			t.Fatalf("%s created a Pod whose template asked for an exemption, and it took 4 devices unaccounted", controller)
		}
	}
}

// A device request can arrive as a limit, as a request, or on an init container, and BuildJob sets only the
// limit.
// A guard that read one of the three would be bypassed by writing the other.
func TestEveryShapeOfDeviceRequestIsCounted(t *testing.T) {
	for _, row := range []struct {
		name   string
		mutate func(*corev1.Pod)
	}{
		{"limit only", nil},
		{"request only", func(p *corev1.Pod) {
			p.Spec.Containers[0].Resources.Limits = corev1.ResourceList{}
			p.Spec.Containers[0].Resources.Requests = corev1.ResourceList{
				gpuResource: *resource.NewQuantity(1, resource.DecimalSI),
			}
		}},
		{"init container", func(p *corev1.Pod) {
			p.Spec.Containers[0].Resources.Limits = corev1.ResourceList{}
			p.Spec.InitContainers = []corev1.Container{{
				Name: "warm", Image: "busybox",
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{gpuResource: *resource.NewQuantity(1, resource.DecimalSI)},
				},
			}}
		}},
	} {
		t.Run(row.name, func(t *testing.T) {
			v := gpuValidator(t)
			if ask(t, v, tenantUser, gpuPod(1, row.mutate)).Allowed {
				t.Fatalf("a device requested as %s was not counted, so the guard is bypassed by writing it that way",
					row.name)
			}
		})
	}
}

// A read that fails must refuse, for the same reason the webhook's failurePolicy is Fail.
func TestALookupFailureRefusesAndSaysWhy(t *testing.T) {
	v := &GPUPodValidator{Reader: erroringClient{}, decoder: admission.NewDecoder(scheme.Scheme)}
	res := ask(t, v, jobControllerUser, gpuPod(1, ownedBy("train-1")))
	if res.Allowed {
		t.Fatal("admitted a device request without establishing whether it was queued")
	}
	if !strings.Contains(res.Result.Message, "unreachable") {
		t.Fatalf("the refusal does not carry the cause, so an outage reads as a policy decision: %s",
			res.Result.Message)
	}
}

// A Pod carrying the queue label needs no owner: Kueue's pod integration charges it directly.
//
// The label is a bill, not a permission.
// Forging it does not obtain free capacity — it obtains metered capacity, which is what the guard is for.
// Verified on the cluster: a bare Pod labelled queue-name got an admitted Kueue Workload.
//
// Mutation that turns this red: remove the queue-label branch, which also breaks every serving Pod.
func TestALabelledPodIsAdmittedWithoutAnyOwner(t *testing.T) {
	v := gpuValidator(t)
	res := ask(t, v, tenantUser, gpuPod(1, func(p *corev1.Pod) {
		p.Labels = map[string]string{kueueQueueLabel: "gpu-premium"}
	}))
	if !res.Allowed {
		t.Fatalf("refused a Pod Kueue would charge: %s", res.Result.Message)
	}
}

// The label is a bill only when Kueue sends it: Kueue's Pod webhook (v0.18.3, `Default`) returns before gating
// or labelling a Pod whose controller owner is a queued Job, because it takes the Job's Workload to be paying.
// A tenant writing that ownerReference beside the label gets a Pod nothing charges (codex audit, 2026-10-28).
//
// Mutation that turns this red: admit every queue-labelled Pod again, whoever wrote its owner.
func TestAQueueLabelDoesNotLaunderAForgedOwner(t *testing.T) {
	v := gpuValidator(t, queuedJob("train-1", "team-a-queue"))
	res := ask(t, v, tenantUser, gpuPod(2, func(p *corev1.Pod) {
		ownedBy("train-1")(p)
		p.Labels = map[string]string{kueueQueueLabel: "team-a-queue"}
	}))
	if res.Allowed {
		t.Fatal("a tenant obtained devices with a queue label and an ownerReference to a queued Job it did not create")
	}
	if !strings.Contains(res.Result.Message, tenantUser) {
		t.Fatalf("the refusal does not name who asked: %s", res.Result.Message)
	}
}

// The Job controller's own Pod may carry the label too, when the Job's template does; its owner is real, and the
// queued Job pays for it.
func TestALabelledPodFromAQueuedJobIsAdmitted(t *testing.T) {
	v := gpuValidator(t, queuedJob("train-1", "team-a-queue"))
	res := ask(t, v, jobControllerUser, gpuPod(1, func(p *corev1.Pod) {
		ownedBy("train-1")(p)
		p.Labels = map[string]string{kueueQueueLabel: "team-a-queue"}
	}))
	if !res.Allowed {
		t.Fatalf("refused a labelled Pod the Job controller created for a queued Job: %s", res.Result.Message)
	}
}

// A serving Pod is created by the ReplicaSet controller with the label from its template and a ReplicaSet as its
// controller; the controller wrote that owner, so the label still bills it.
//
// Mutation that turns this red: refuse every labelled Pod with an owner, which stops every serving Pod.
func TestALabelledPodFromAReplicaSetIsAdmitted(t *testing.T) {
	v := gpuValidator(t)
	yes := true
	res := ask(t, v, "system:serviceaccount:kube-system:replicaset-controller", gpuPod(1, func(p *corev1.Pod) {
		p.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "engine-abc", UID: "rs-uid", Controller: &yes,
		}}
		p.Labels = map[string]string{kueueQueueLabel: "gpu-premium"}
	}))
	if !res.Allowed {
		t.Fatalf("refused a labelled Pod the ReplicaSet controller created: %s", res.Result.Message)
	}
}

// managed=true is NOT the signal, and the difference is not academic: a Pod carrying it with no queue name
// runs with no Workload at all, so trusting it would admit exactly what this guard refuses.
func TestTheManagedLabelAloneIsNotEnough(t *testing.T) {
	v := gpuValidator(t)
	res := ask(t, v, tenantUser, gpuPod(1, func(p *corev1.Pod) {
		p.Labels = map[string]string{"kueue.x-k8s.io/managed": "true"}
	}))
	if res.Allowed {
		t.Fatal("a Pod was admitted on a label that does not put it in any queue")
	}
}

// A quota is worth what its reclaim is worth, and reclaim waits for termination.
// The tenant being preempted sets terminationGracePeriodSeconds, so without a cap the borrower decides how
// long it keeps a device its owner already reclaimed.
//
// Measured on the cluster before this cap existed: grace 30 held the device 32 seconds after deletion,
// grace 300 held it 301.
//
// Mutation that turns this red: remove the cap, or apply it to Pods with no device request.
func TestAnOverlongGracePeriodIsRefusedForADeviceHolder(t *testing.T) {
	v := gpuValidator(t, queuedJob("train-1", "team-a-queue"))
	long := int64(300)
	res := ask(t, v, jobControllerUser, gpuPod(1, func(p *corev1.Pod) {
		ownedBy("train-1")(p)
		p.Spec.TerminationGracePeriodSeconds = &long
	}))
	if res.Allowed {
		t.Fatal("a Pod may hold a device for five minutes against the owner that reclaimed it")
	}
	if !strings.Contains(res.Result.Message, "300") {
		t.Fatalf("the refusal does not name the value that was asked for: %s", res.Result.Message)
	}
}

// The cap has to leave room for the workloads this platform exists for.
// A training step that checkpoints on SIGTERM needs longer than the 30-second default, and refusing that
// would push tenants to ignore SIGTERM — which the queuelab measured as the behaviour with the worst
// outcome for the quota owner.
func TestAGracePeriodWithinTheCapIsAdmitted(t *testing.T) {
	v := gpuValidator(t, queuedJob("train-1", "team-a-queue"))
	ok := int64(90)
	res := ask(t, v, jobControllerUser, gpuPod(1, func(p *corev1.Pod) {
		ownedBy("train-1")(p)
		p.Spec.TerminationGracePeriodSeconds = &ok
	}))
	if !res.Allowed {
		t.Fatalf("refused a checkpointing workload's grace period: %s", res.Result.Message)
	}
}

// A Pod holding no device delays no reclaim, so the cap must not reach it.
func TestTheGraceCapDoesNotTouchAPodWithNoDevice(t *testing.T) {
	v := gpuValidator(t)
	long := int64(600)
	res := ask(t, v, tenantUser, gpuPod(0, func(p *corev1.Pod) {
		p.Spec.Containers[0].Resources.Limits = corev1.ResourceList{}
		p.Spec.TerminationGracePeriodSeconds = &long
	}))
	if !res.Allowed {
		t.Fatalf("a Pod with no device request was capped: %s", res.Result.Message)
	}
}

// The bypass an architectural review found, as a test: a tenant needs no Job, no owner and no exemption to
// hold a device past any reclaim.
// A queue label is enough, and the queue label is a bill the tenant is happy to pay -- metered capacity held
// for an hour is still held for an hour.
//
// This is the guard's own thesis turned on the guard: the cap was expressed correctly and then placed behind
// two returns that admit, so the field the tenant writes decided the outcome after all.
//
// Mutation that turns this red: move graceTooLong back below the queue-label branch.
func TestALabelledPodCannotHoldADeviceForAnHour(t *testing.T) {
	v := gpuValidator(t)
	hour := int64(3600)
	res := ask(t, v, tenantUser, gpuPod(2, func(p *corev1.Pod) {
		p.Labels = map[string]string{kueueQueueLabel: "gpu-premium"}
		p.Spec.TerminationGracePeriodSeconds = &hour
	}))
	if res.Allowed {
		t.Fatal("a tenant held two devices for an hour against the owner that reclaimed them, by paying for them")
	}
	if !strings.Contains(res.Result.Message, "3600") {
		t.Fatalf("the refusal does not name the value that was asked for: %s", res.Result.Message)
	}
}

// An annotated Pod is capped on grace like any other, and refused for its grace rather than for anything else.
// Asserting only that it was refused would stay green if the grace cap were removed, since the Pod is refused
// on accounting grounds anyway now that the annotation grants nothing.
//
// Mutation that turns this red: move graceTooLong below the accounting checks.
func TestAnAnnotatedPodIsStillCappedOnGrace(t *testing.T) {
	v := gpuValidator(t)
	hour := int64(3600)
	res := ask(t, v, "system:serviceaccount:kube-system:daemon-set-controller", gpuPod(1, func(p *corev1.Pod) {
		p.Annotations = map[string]string{exemptAnnotation: "true"}
		p.Spec.TerminationGracePeriodSeconds = &hour
	}))
	if res.Allowed {
		t.Fatal("an unaccounted device holder was also allowed to hold it for an hour")
	}
	if !strings.Contains(res.Result.Message, "3600") {
		t.Fatalf("refused for something other than its grace: %s", res.Result.Message)
	}
}

// And the legitimate labelled Pod still passes, or the fix above would be refusing every serving Pod on the
// platform rather than closing a bypass.
func TestALabelledPodWithAnOrdinaryGracePeriodStillPasses(t *testing.T) {
	v := gpuValidator(t)
	ok := int64(90)
	res := ask(t, v, tenantUser, gpuPod(1, func(p *corev1.Pod) {
		p.Labels = map[string]string{kueueQueueLabel: "gpu-premium"}
		p.Spec.TerminationGracePeriodSeconds = &ok
	}))
	if !res.Allowed {
		t.Fatalf("refused a checkpointing workload Kueue would charge: %s", res.Result.Message)
	}
}

// askUpdate puts an update of a Pod through the handler as `user` would.
func askUpdate(t *testing.T, v *GPUPodValidator, user string, oldPod, newPod *corev1.Pod) admission.Response {
	t.Helper()
	oldRaw, err := json.Marshal(oldPod)
	if err != nil {
		t.Fatal(err)
	}
	newRaw, err := json.Marshal(newPod)
	if err != nil {
		t.Fatal(err)
	}
	return v.Handle(context.Background(), admission.Request{
		Operation: admissionv1.Update,
		UserInfo:  authenticationv1.UserInfo{Username: user},
		Object:    runtime.RawExtension{Raw: newRaw},
		OldObject: runtime.RawExtension{Raw: oldRaw},
	})
}

// A queued GPU Pod as Kueue leaves it before admission: the queue label, the managed label and the gate.
func queuedGPUPod(gated bool) *corev1.Pod {
	return gpuPod(1, func(p *corev1.Pod) {
		p.Labels = map[string]string{kueueQueueLabel: "q", kueueManagedLabel: "true"}
		if gated {
			p.Spec.SchedulingGates = []corev1.PodSchedulingGate{{Name: kueueAdmissionGate}}
		}
	})
}

// Kueue v0.18.3 lets a Pod's writer strip its gate and managed label, and then ignores the Pod; this guard does not.
//
// Mutations that turn this red: drop UPDATE handling, the label check, or the gate check, or let any user ungate.
func TestAGPUPodCannotBeTakenOutOfKueueByAnUpdate(t *testing.T) {
	v := gpuValidator(t)
	gated := queuedGPUPod(true)

	ungated := queuedGPUPod(false)
	if res := askUpdate(t, v, tenantUser, gated, ungated); res.Allowed {
		t.Fatal("a tenant removed Kueue's admission gate from a GPU Pod")
	}
	if res := askUpdate(t, v, kueueControllerUser, gated, ungated); !res.Allowed {
		t.Fatalf("Kueue was refused its own ungating: %s", res.Result.Message)
	}

	unmanaged := queuedGPUPod(true)
	delete(unmanaged.Labels, kueueManagedLabel)
	if res := askUpdate(t, v, tenantUser, gated, unmanaged); res.Allowed {
		t.Fatal("a tenant removed the managed label from a GPU Pod")
	}
	relabelled := queuedGPUPod(true)
	relabelled.Labels[kueueManagedLabel] = "false"
	if res := askUpdate(t, v, kueueControllerUser, gated, relabelled); res.Allowed {
		t.Fatal("the managed label was changed")
	}

	annotated := queuedGPUPod(true)
	annotated.Annotations = map[string]string{"note": "x"}
	if res := askUpdate(t, v, tenantUser, gated, annotated); !res.Allowed {
		t.Fatalf("an unrelated update was refused: %s", res.Result.Message)
	}
	cpu := gpuPod(0, nil)
	if res := askUpdate(t, v, tenantUser, cpu, cpu); !res.Allowed {
		t.Fatal("a Pod with no device was judged on update")
	}
}

// The queue is read from the batch/v1 Job of the owner's name, so the owner must be that Job and not another resource of kind Job.
// A custom resource called Job in another group would otherwise be admitted on the label of an unrelated batch Job that shares its name.
//
// Mutation that turns this red: compare the owner's kind alone and drop the API group.
func TestAnOwnerOfKindJobInAnotherGroupDoesNotTraceToAQueue(t *testing.T) {
	v := gpuValidator(t, queuedJob("train-1", "team-a-queue"))
	yes := true
	res := ask(t, v, jobControllerUser, gpuPod(1, func(p *corev1.Pod) {
		p.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: "example.io/v1", Kind: "Job", Name: "train-1", UID: "other-uid", Controller: &yes,
		}}
	}))
	if res.Allowed {
		t.Fatal("a Pod owned by a Job of another API group was admitted on a batch Job's queue label")
	}
	// The same Pod under the batch/v1 owner is admitted, so the refusal above is the group and nothing else.
	if res := ask(t, v, jobControllerUser, gpuPod(1, ownedBy("train-1"))); !res.Allowed {
		t.Fatalf("the batch/v1 twin of that Pod was refused: %s", res.Result.Message)
	}
}
