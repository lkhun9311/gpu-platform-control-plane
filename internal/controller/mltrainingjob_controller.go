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

package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	kueuev1beta1 "sigs.k8s.io/kueue/apis/kueue/v1beta1"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/gpuclass"
)

// MLTrainingJobReconciler reconciles a MLTrainingJob object
type MLTrainingJobReconciler struct {
	client.Client
	Scheme *runtime.Scheme

	// APIReader reads around the informer cache, for the restart barrier: a cache that has not yet seen a Pod or a
	// Workload answers NotFound, and NotFound is the answer that would start a new attempt next to a running rank.
	// Nil falls back to the client, which only tests that drive Reconcile by hand do.
	APIReader client.Reader
}

// +kubebuilder:rbac:groups=platform.lkhun9311.github.io,resources=mltrainingjobs,verbs=get;list;watch;update
// +kubebuilder:rbac:groups=platform.lkhun9311.github.io,resources=mltrainingjobs/status,verbs=update
// +kubebuilder:rbac:groups=platform.lkhun9311.github.io,resources=mltrainingjobs/finalizers,verbs=update
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;update;delete
// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=workloads,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update

// Reconcile syncs an owned, suspended batch/v1 Job from the MLTrainingJob spec.
//
// Suspend is set true only when the Job is first created.
//
// Kueue flips it to false to admit the workload, and this reconciler never touches it again on update, or the operator and Kueue would fight over the field forever.
func (r *MLTrainingJobReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	var mltj platformv1.MLTrainingJob
	if err := r.Get(ctx, req.NamespacedName, &mltj); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// Handle deletion: the owned Job carries a controller owner reference, so garbage collection removes it.
	//
	// The reconciler only needs to drop the finalizer once that has had a chance to happen.
	// A restartable job first retires its ranks, whose Pods hold finRankStopped until they are known to have stopped,
	// so its deletion is not a way around the stop barrier.
	if !mltj.DeletionTimestamp.IsZero() {
		if controllerutil.ContainsFinalizer(&mltj, mlTrainingJobFinalizer) {
			if restartable(&mltj) {
				done, err := r.retireOnDelete(ctx, &mltj)
				if err != nil {
					return ctrl.Result{}, err
				}
				if !done {
					return ctrl.Result{RequeueAfter: stopPoll}, nil
				}
			}
			controllerutil.RemoveFinalizer(&mltj, mlTrainingJobFinalizer)
			if err := r.Update(ctx, &mltj); err != nil {
				return ctrl.Result{}, fmt.Errorf("remove finalizer from mltrainingjob %s: %w", mltj.Name, err)
			}
		}
		return ctrl.Result{}, nil
	}

	// Ensure the finalizer is present before doing any work.
	if !controllerutil.ContainsFinalizer(&mltj, mlTrainingJobFinalizer) {
		controllerutil.AddFinalizer(&mltj, mlTrainingJobFinalizer)
		if err := r.Update(ctx, &mltj); err != nil {
			return ctrl.Result{}, fmt.Errorf("add finalizer to mltrainingjob %s: %w", mltj.Name, err)
		}
		return ctrl.Result{}, nil
	}

	existing := &batchv1.Job{}
	if conflict, err := r.ownedConflict(ctx, &mltj, existing); err != nil {
		return ctrl.Result{}, fmt.Errorf("check job ownership %s/%s: %w", mltj.Namespace, mltj.Name, err)
	} else if conflict {
		return r.refuseForeignJob(ctx, &mltj)
	}
	jobExists := !existing.CreationTimestamp.IsZero()

	// A job that may restart runs its attempts through their own lifecycle; every other job keeps the path below.
	if restartable(&mltj) {
		return r.reconcileRestartable(ctx, &mltj)
	}

	// A job whose Job finished stays finished when that Job is cleaned up: recreating it here would run the training
	// again, on paid devices and over its own outputs, after status already said it ended (codex review r8).
	// A Failed from a name conflict is not this; it recovers once the name is free.
	if !jobExists && mltjFinished(&mltj) {
		return ctrl.Result{}, nil
	}

	// A distributed job's ranks resolve rank 0 through its Service as soon as they start, so the Service comes first.
	//
	// What it blocks is creating the Job, and only that.
	// Once a Job exists its status is still translated below, so a Service lost mid-run cannot freeze the phase of a job that goes on to finish.
	var rendezvous *metav1.Condition
	var rendezvousRequeue time.Duration
	if mltj.Spec.Distributed != nil {
		ready, cond, err := r.ensureRendezvousService(ctx, &mltj)
		if err != nil {
			return ctrl.Result{}, err
		}
		rendezvous = cond
		if !ready {
			// Owns(Service) sees only Services this job owns, so a foreign one going away enqueues nothing; the retry is what notices.
			rendezvousRequeue = rendezvousRetry
			if cond == nil {
				rendezvousRequeue = time.Second
			}
			if !jobExists {
				if cond != nil {
					// Pending, the phase a job is in before its Job exists, and deliberately not Failed: nothing has run, and the job starts by itself once the name is free.
					if err := r.setMLTJPending(ctx, &mltj,
						admittedCondition(metav1.ConditionFalse, "RendezvousServiceUnavailable"), cond); err != nil {
						return ctrl.Result{}, err
					}
				}
				return ctrl.Result{RequeueAfter: rendezvousRequeue}, nil
			}
		}
	}

	// A rendezvousRequeue is set exactly when the Service is not ready, which is the other verdict a create needs.
	job, conflict, err := r.syncPlainJob(ctx, &mltj, rendezvousRequeue == 0)
	if err != nil {
		return r.syncFailed(ctx, &mltj, err)
	}
	if conflict {
		return r.refuseForeignJob(ctx, &mltj)
	}
	if job == nil {
		// The Job went away after the first read, and creating one now would act on a verdict taken while it existed.
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}

	log.Info("Synced training job", "mlTrainingJob", req.String())

	wl, err := r.getWorkloadForJob(ctx, job)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("get kueue workload for job %s/%s: %w", mltj.Namespace, mltj.Name, err)
	}

	phase, cond := computeMLTJPhase(job, wl, mltj.Spec.Distributed != nil)
	// Kueue's own admission stamp, not this controller's clock, for the start of the wait it reports.
	var admittedAt *metav1.Time
	if wl != nil {
		admittedAt = kueueAdmittedStamp(wl.Status.Conditions)
	}
	// Nil when the Job has not reported readiness, so an unknown count is absent rather than a zero nobody measured.
	var readyRanks *int32
	if mltj.Spec.Distributed != nil && job.Status.Ready != nil {
		readyRanks = new(*job.Status.Ready)
	}
	if err := r.setMLTJPhaseOfJob(ctx, &mltj, phase, cond, admittedAt, readyRanks, rendezvous); err != nil {
		return ctrl.Result{}, err
	}

	return ctrl.Result{RequeueAfter: rendezvousRequeue}, nil
}

// syncFailed reports a Job the API server refused as invalid in status, and returns every other error.
//
// A refused create is a property of the spec, and it does not change by retrying.
// Returned as an error it would repeat on every pass with nothing on the object saying why no Job exists.
// Only for the create, which syncPlainJob marks: a refused update leaves a Job that runs, and Failed would be false of it.
func (r *MLTrainingJobReconciler) syncFailed(ctx context.Context, mltj *platformv1.MLTrainingJob, err error) (ctrl.Result, error) {
	if errors.Is(err, errJobCreateRefused) {
		msg := fmt.Sprintf("the API server refused the Job rendered from this spec: %v", err)
		// The API server echoes the refused value, and a condition message has a length limit of its own.
		if len(msg) > maxConditionMessage {
			msg = msg[:maxConditionMessage] + "..."
		}
		return r.markFailed(ctx, mltj, mltjReasonJobInvalid, msg)
	}
	return ctrl.Result{}, fmt.Errorf("sync training job %s/%s: %w", mltj.Namespace, mltj.Name, err)
}

// refuseForeignJob reports a Job of the same name this MLTrainingJob does not own.
//
// A job that already finished keeps its finished status.
// Marking it Failed would rewrite the phase mltjFinished reads, and once the foreign Job went away the job would be
// created and run again.
func (r *MLTrainingJobReconciler) refuseForeignJob(ctx context.Context, mltj *platformv1.MLTrainingJob) (ctrl.Result, error) {
	logf.FromContext(ctx).Info("Job exists and is not owned by this MLTrainingJob; refusing to adopt", "name", mltj.Name)
	// A restartable job that ended is read by its own rule, because its last attempt stays Active in status after the
	// Job completed and would be stopped and replaced once the foreign Job went away.
	if restartable(mltj) && restartableEnded(mltj) {
		// It still releases its held ranks, which nothing but a pass of this job would ever do.
		return r.releaseFinished(ctx, mltj)
	}
	if !restartable(mltj) && mltjFinished(mltj) {
		return ctrl.Result{}, nil
	}
	return r.markFailed(ctx, mltj, mltjReasonConflict, "a Job of the same name is not owned by this MLTrainingJob")
}

// syncPlainJob creates the Job of a job that does not restart, or updates the one it owns, and reports a Job of the same name it does not own.
//
// A missing Job is created only when the job is not finished and rendezvousReady says its Service is ready.
// Reconcile skips this call for a missing Job in either case, and the check is repeated here so a Job that disappears
// after that first read is not recreated on a verdict taken while it existed.
func (r *MLTrainingJobReconciler) syncPlainJob(ctx context.Context, mltj *platformv1.MLTrainingJob, rendezvousReady bool) (*batchv1.Job, bool, error) {
	desired := BuildJob(mltj)
	// A finished job is not run again, and a distributed one does not start before its rendezvous Service.
	mayCreate := rendezvousReady && !mltjFinished(mltj)
	// Which write was sent is known only inside the sync, which reads the Job again before it decides.
	creating := false
	// Ownership is decided again on the copy synced here, because the name can change hands after the check in Reconcile.
	job, conflict, err := syncOwnedChild(ctx, r.Client, r.apiReader(), r.Scheme, mltj, client.ObjectKeyFromObject(mltj), mayCreate,
		func() *batchv1.Job { return &batchv1.Job{} },
		func(job *batchv1.Job, create bool) {
			// Suspend and the pod template are set once, on create, and never touched again.
			//
			// Suspend must stay untouched after that so Kueue can unsuspend to admit the workload.
			//
			// The template is immutable once the Job exists (its labels must keep matching the server-assigned selector), so re-sending our locally built copy on every reconcile would fail validation.
			creating = create
			if create {
				job.Spec.Suspend = new(true)
				job.Spec.Template = desired.Spec.Template
				// Copied by name because this path copies only what it names: left behind, completionMode would default to NonIndexed and backoffLimit to 6, and a failed rank would be replaced by one that cannot rejoin.
				// Both are nil for a job without distributed, which is what the API server defaulted before.
				job.Spec.CompletionMode = desired.Spec.CompletionMode
				job.Spec.BackoffLimit = desired.Spec.BackoffLimit
			}
			// Merge the desired labels in rather than replacing the map, so any label Kueue or the apiserver adds to the Job is preserved across reconciles.
			if job.Labels == nil {
				job.Labels = map[string]string{}
			}
			maps.Copy(job.Labels, desired.Labels)
			job.Spec.Parallelism = desired.Spec.Parallelism
			job.Spec.Completions = desired.Spec.Completions
		})
	if creating && apierrors.IsInvalid(err) {
		err = fmt.Errorf("%w: %w", errJobCreateRefused, err)
	}
	return job, conflict, err
}

// errJobCreateRefused marks a Job create the API server refused as invalid.
var errJobCreateRefused = errors.New("job create refused as invalid")

// maxConditionMessage keeps a condition message far inside the API's limit of 32768 characters.
const maxConditionMessage = 1024

// rendezvousRetry is how often a distributed job blocked by a Service it does not own checks whether the name is free.
const rendezvousRetry = 30 * time.Second

// StateVolumeName is the Pod-local name tying the volume to its mount.
//
// It is not the claim's name.
// A Pod may only ever hold one of these, so a fixed name keeps the rendered template a function of the
// claim and path alone -- two jobs mounting different claims render the same spelling, which is what
// lets the termination canary compare templates across runs.
//
// Exported because the canary has to REMOVE by this name what BuildJob attaches by it, and the two must not
// be able to disagree.
// Spelling "state" again in cmd/queuelabrun would be the copy kept in step by hand that canary.go's
// renderedPodTemplate argues against: two values that have to be updated together are the drift, not a check
// on it.
// That package already links this one, so sharing the constant costs nothing new.
const StateVolumeName = "state"

// SharedMemoryVolumeName is the Pod-local name of the memory-backed volume mounted at /dev/shm in a Pod with more than one GPU.
//
// Exported for the same reason as StateVolumeName: a reader of a rendered template must be able to name it without spelling it again.
const SharedMemoryVolumeName = "dshm"

// sharedMemorySize is the size of that volume.
//
// The NCCL 2.21.5 user guide's troubleshooting page says NCCL "creates shared memory segments in /dev/shm" for inter-process communication, that too little makes initialization fail, and that a container should be given `--shm-size=1g`.
// A container runtime's default /dev/shm is commonly 64 MiB, which several NCCL processes in one Pod can exhaust.
// The number is the guide's, not a measurement here (docs/superpowers/specs/2026-10-27-four-gpu-nccl-design.md).
var sharedMemorySize = resource.MustParse("1Gi")

// sharedMemoryVolume is the /dev/shm volume for a Pod that may run one process per GPU.
//
// It is rendered only when gpuCount > 1, because a Pod with one GPU runs one NCCL process and has no peer in it to share memory with.
// Memory-backed, so it is RAM charged to the Pod, and bounded by sizeLimit so a runaway writer is evicted rather than taking the node's memory.
//
// It changes the template rendered for the termination canary's probe job, whose gpuCount is 7, so every canary taken before it must be retaken; the same trade driverCapabilities made, made here before a multi-GPU node exists.
func sharedMemoryVolume() corev1.Volume {
	size := sharedMemorySize.DeepCopy()
	return corev1.Volume{
		Name: SharedMemoryVolumeName,
		EmptyDir: &corev1.EmptyDirVolumeSource{
			Medium: corev1.StorageMediumMemory, SizeLimit: &size,
		},
	}
}

// stateVolumeAt reports whether the spec's state volume is mounted at dir, compared as cleaned paths so /dev/shm/ is /dev/shm.
func stateVolumeAt(sv *platformv1.StateVolume, dir string) bool {
	return sv != nil && path.Clean(sv.MountPath) == dir
}

// BuildJob renders the desired batch/v1 Job for a training job.
//
// Suspend is deliberately absent here: the caller decides whether to set it, since it only applies on the create path and must never be reconciled on update, as Kueue owns it after admission.
//
// It is exported, and takes no receiver, because the Pod template below is the one thing about this controller another binary has to be able to ask about without running it: cmd/queuelabrun keys its termination qualification on this template, so that adding a preStop hook or a grace period here invalidates a reading taken before the change instead of quietly changing what a run measures.
//
// That makes one property of this function load-bearing outside this package, and it was already true when the receiver was still here and unused: it must stay a pure function of its argument.
//
// A later version that read anything off the client, the manager or the cluster would still render a Job for the reconciler and would panic or lie for a caller that has none of those.
func BuildJob(mltj *platformv1.MLTrainingJob) *batchv1.Job {
	return buildJob(mltj, 0)
}

// buildJob renders the Job for one attempt of a restartable distributed job, or, with attempt 0, the one Job every
// other job has; attempt 0 must render byte for byte what BuildJob always rendered, because the termination canary
// fingerprints that template.
func buildJob(mltj *platformv1.MLTrainingJob, attempt int32) *batchv1.Job {
	labels := map[string]string{kueueQueueLabel: mltj.Spec.Queue}
	pod := corev1.PodSpec{
		RestartPolicy: corev1.RestartPolicyNever,
		Containers: []corev1.Container{{
			Name:    "trainer",
			Image:   mltj.Spec.Image,
			Command: mltj.Spec.Command,
			Env:     driverCapabilities(mltj.Spec.GPUCount),
			Resources: corev1.ResourceRequirements{
				Limits: corev1.ResourceList{nvidiaGPUResource: *resource.NewQuantity(int64(mltj.Spec.GPUCount), resource.DecimalSI)},
			},
		}},
	}
	// The class the job names is stated as a toleration, and only for a job that asks for a device.
	//
	// Kueue gives a pod set only a flavor whose taint it tolerates, so under a policy with class limits this is
	// what charges the job to its own class and to no other.
	// Kueue then writes the node selector of that flavor into the Pod, so the class that is charged and the class
	// the Pod runs on come from one decision.
	//
	// A node selector is not rendered here, on purpose.
	// The scheduler would enforce it under a policy with one plain limit as well, where nodes need no class label,
	// and every job on such a cluster would stay Pending.
	// A toleration for a taint no node carries changes nothing there.
	//
	// It changes the rendered template of every GPU job, so a termination canary taken before it must be taken again.
	if mltj.Spec.GPUCount > 0 && mltj.Spec.GPUClass != "" {
		pod.Tolerations = []corev1.Toleration{gpuclass.Toleration(mltj.Spec.GPUClass)}
	}
	// Attached only when the spec asks for one, and that conditional is what keeps every termination canary
	// taken before this change valid.
	//
	// The canary fingerprints the template this very function renders for templateProbeJob, and that synthetic
	// job DOES set a state volume -- so this branch is taken for it and the hash covers the rendered mount.
	// Measured rather than assumed: the rendering carries a volume named `state` with claim
	// `template-probe-state` mounted at `/template-probe-state`.
	//
	// What the hash covers and what the probe EXECUTES are two different statements, and an earlier version
	// of this comment collapsed them -- it claimed the branch was not taken at all.
	// The Pod the canary runs has the volume stripped back off by probePodFrom, because a Pod naming a claim
	// nobody created would sit Pending forever and the canary SCHEDULES its probe.
	//
	// So the cost is narrower than it used to be written, and still real: the hash notices a change to this
	// mount, and no canary ever RUNS one.
	// That is why the pre-registration made a controller-path envtest a requirement of this work rather
	// than an option -- without one, the only thing between a mis-rendered mount and a paid session is a
	// reading no instrument takes.
	if sv := mltj.Spec.StateVolume; sv != nil {
		pod.Volumes = []corev1.Volume{{
			Name:                  StateVolumeName,
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: sv.ClaimName},
		}}
		pod.Containers[0].VolumeMounts = []corev1.VolumeMount{{
			Name: StateVolumeName, MountPath: sv.MountPath,
		}}
	}
	// A state volume the spec put at /dev/shm already occupies the path, and a second mount there would make the
	// API server refuse the whole Job; the tenant's volume wins, because it is the one the spec named.
	if mltj.Spec.GPUCount > 1 && !stateVolumeAt(mltj.Spec.StateVolume, "/dev/shm") {
		pod.Volumes = append(pod.Volumes, sharedMemoryVolume())
		pod.Containers[0].VolumeMounts = append(pod.Containers[0].VolumeMounts, corev1.VolumeMount{
			Name: SharedMemoryVolumeName, MountPath: "/dev/shm",
		})
	}
	job := &batchv1.Job{
		Name: mltj.Name, Namespace: mltj.Namespace, Labels: labels,
		Spec: batchv1.JobSpec{
			Parallelism: new(defaultOne(mltj.Spec.Parallelism)),
			Completions: new(defaultOne(mltj.Spec.Completions)),
			Template:    corev1.PodTemplateSpec{Spec: pod},
		},
	}
	if mltj.Spec.Distributed != nil {
		applyDistributed(job, mltj, attempt)
	}
	if attempt > 0 {
		// The Job controller copies a template's finalizers onto every Pod it creates (checked on kind v1.31), so no
		// rank Pod exists without it, even one the controller never sees before it is lost; attempt 0 is untouched.
		job.Spec.Template.Finalizers = []string{finRankStopped}
	}
	return job
}

// driverCapabilities states which NVIDIA driver libraries this Pod needs mounted into it, for a Pod that asks for a device.
//
// nvidia-container-toolkit does not ship a CUDA runtime into a container: it bind-mounts the HOST's driver libraries, and which of them it mounts is decided by NVIDIA_DRIVER_CAPABILITIES at container CREATION.
// The workload cannot set it, because by the time any process in the container runs, the mounts have already been decided.
//
// Leaving it unset means taking whatever the toolkit on that node defaults to, and the default is the problem.
// Historically it was "utility", which mounts nvidia-smi and libnvidia-ml and NOT libcuda.so.1 -- "compute" is what mounts the one a CUDA program loads.
// Newer toolkit builds default to "utility,compute" and CDI-based setups are more permissive still, so whether a container gets libcuda depends on the AMI, the toolkit version and the runtime mode rather than on anything this repository states.
//
// The failure that produces is silent and expensive.
// A GPU is allocated, the Pod starts, the workload's ctypes.CDLL("libcuda.so.1") raises, it falls back to the CPU loop, and the run completes with plausible iteration counts and device-not-observed -- indistinguishable from a cluster with no cards at all.
// That is exactly the outcome the alpine-to-glibc image move was made to prevent; the move fixed the linkage half and left this half to a default.
//
// It is set only when a device is requested.
// A Pod asking for no GPU that declared driver capabilities anyway would be making a claim about hardware it has not been given.
//
// This changes the rendered Pod template, so it changes podTemplateHashOf and invalidates every termination canary taken before it -- by design, and the reason to do it before a GPU node exists rather than after: the re-take is free on a cluster whose workers are already there.
func driverCapabilities(gpuCount int32) []corev1.EnvVar {
	if gpuCount <= 0 {
		return nil
	}
	return []corev1.EnvVar{{Name: "NVIDIA_DRIVER_CAPABILITIES", Value: "compute,utility"}}
}

// defaultOne returns v, or 1 when v is not positive.
//
// The CRD's kubebuilder default of 1 only applies when the field is omitted from a request payload.
//
// It does not backfill a zero-value struct built in Go, so BuildJob applies the same default explicitly.
func defaultOne(v int32) int32 {
	if v <= 0 {
		return 1
	}
	return v
}

// markFailed reflects a deterministic failure into status as Failed with the JobSynced condition set to False.
//
// It returns a RequeueAfter so the job recovers automatically once the blocking condition clears, since a conflicting foreign Job is not owned and so does not trigger the owned-Job watch.
func (r *MLTrainingJobReconciler) markFailed(ctx context.Context, mltj *platformv1.MLTrainingJob, reason, msg string) (ctrl.Result, error) {
	desired := mltj.Status.DeepCopy()
	phaseChanged := desired.Phase != mltjPhaseFailed
	desired.Phase = mltjPhaseFailed
	desired.ObservedGeneration = mltj.Generation
	meta.SetStatusCondition(&desired.Conditions, metav1.Condition{
		Type: mltjCondSynced, Status: metav1.ConditionFalse, Reason: reason, Message: msg, ObservedGeneration: mltj.Generation,
	})
	if !equality.Semantic.DeepEqual(mltj.Status, *desired) {
		if phaseChanged {
			now := metav1.Now()
			desired.LastTransitionTime = &now
		}
		mltj.Status = *desired
		if err := r.Status().Update(ctx, mltj); err != nil {
			return ctrl.Result{}, fmt.Errorf("update mltrainingjob status %s/%s to Failed: %w", mltj.Namespace, mltj.Name, err)
		}

		// Count the transition only after the status write succeeds, so a reconcile that finds the object already Failed does not inflate the metric.
		mlTrainingJobFailedTotal.WithLabelValues(reason).Inc()

		// The phase counter tracks every entry into a phase, so a failure reached here counts the same as one reached through the normal phase translation.
		if phaseChanged {
			mlTrainingJobPhaseTotal.WithLabelValues(mltjPhaseFailed).Inc()
		}
	}
	return ctrl.Result{RequeueAfter: time.Minute}, nil
}

// computeMLTJPhase derives the training phase from the Job and its Kueue Workload.
//
// Kueue admission is read from the Workload's Admitted condition, since the Job's suspend flag alone is ambiguous mid-transition.
func computeMLTJPhase(job *batchv1.Job, wl *kueuev1beta1.Workload, distributed bool) (string, metav1.Condition) {
	if isJobConditionTrue(job, batchv1.JobFailed) {
		return mltjPhaseFailed, admittedCondition(metav1.ConditionFalse, "JobFailed")
	}
	if isJobConditionTrue(job, batchv1.JobComplete) {
		return mltjPhaseSucceeded, admittedCondition(metav1.ConditionTrue, mltjReasonJobComplete)
	}
	// Running means at least one Pod reported Ready.
	// Active cannot say even that a node took it.
	//
	// `.status.active` counts pending Pods as well as running ones, so a job whose Pod no node would take
	// reported Running -- measured at 145 of 145 samples across 179.1 s in two arms of the fragmentation
	// study (docs/11_WHAT_THIS_MEASURED.md, finding 6).
	// The cost is not only a wrong phase: the running end of admitToRunningSeconds is recorded on entry
	// into this phase, so the platform's own latency metric was taken from a moment that never happened.
	//
	// `.status.ready` counts active, non-terminating Pods whose Ready condition is true.
	// That is STRICTER than "a node accepted it": a scheduled Pod whose readiness probe has not passed is
	// running and is not counted here, so this phase now carries readiness delay as well as watch lag.
	// Job status offers no "scheduled" count, and of the two it does offer this is the one that cannot be
	// true of a Pod nothing would place.
	//
	// The Job controller computes the field, not the API server, and it writes a non-nil pointer even for
	// zero.
	// A nil is therefore a cluster too old to report it, which is unknown rather than "nothing is
	// running" -- so it falls through to Admitted rather than reinstating the Active reading, which would
	// restore exactly the defect this replaces.
	//
	// A distributed job needs every rank, not one: its ranks rendezvous before the first step, so a job
	// missing any of them does no work at all.
	// One Ready rank of two is what Finding 10 measured reported as Running for 598.1 s while the other rank
	// had no node and Kueue's own readiness rule counted it unready.
	if job.Status.Ready != nil && *job.Status.Ready > 0 && (!distributed || ranksReady(job)) {
		return mltjPhaseRunning, admittedCondition(metav1.ConditionTrue, "PodsRunning")
	}
	if wl != nil && meta.IsStatusConditionTrue(wl.Status.Conditions, kueuev1beta1.WorkloadAdmitted) {
		return mltjPhaseAdmitted, admittedCondition(metav1.ConditionTrue, "QuotaReserved")
	}
	return mltjPhasePending, admittedCondition(metav1.ConditionFalse, "QueuedForAdmission")
}

// ranksReady reports whether every Pod of the Job is Ready or has already succeeded.
//
// It is Kueue v0.18.3's (*Job).PodsReady and podsCount, so that the platform and the admission controller
// count the same Job's ranks the same way.
// Succeeded ranks count because ranks finish at different moments, and a gang whose first rank exited is
// still the gang that ran; the uncounted ones are Pods the Job controller has seen finish and not yet added.
//
// The caller also requires one rank still Ready, which Kueue does not, and the difference is deliberate.
// Kueue asks whether the ranks came up, and every rank having succeeded answers yes; this phase says what is
// happening now.
// Without that requirement a job whose ranks all exited, seen before the Job carries Complete (it carried
// SuccessCriteriaMet alone for 21 to 28 ms in Finding 10's four finishing runs), would enter Running at its
// end, and a controller that missed the ranks' readiness would record its completion as the moment they
// started.
func ranksReady(job *batchv1.Job) bool {
	// The API server defaults parallelism to 1, so nil only reaches here from a hand-built Job.
	want := int32(1)
	if p := job.Spec.Parallelism; p != nil {
		want = *p
	}
	if c := job.Spec.Completions; c != nil && *c < want {
		want = *c
	}
	done := job.Status.Succeeded
	if u := job.Status.UncountedTerminatedPods; u != nil {
		done += int32(len(u.Succeeded))
	}
	return *job.Status.Ready+done >= want
}

// isJobConditionTrue reports whether the Job carries the given condition type with status True.
func isJobConditionTrue(job *batchv1.Job, condType batchv1.JobConditionType) bool {
	for i := range job.Status.Conditions {
		if job.Status.Conditions[i].Type == condType {
			return job.Status.Conditions[i].Status == corev1.ConditionTrue
		}
	}
	return false
}

// admittedCondition builds the MLTrainingJob Admitted condition for a phase transition.
//
// The message is left empty; the reason and the phase it is paired with already say what happened.
// mltjFinished reports whether the job's own Job completed or failed, as computeMLTJPhase recorded it.
func mltjFinished(mltj *platformv1.MLTrainingJob) bool {
	c := meta.FindStatusCondition(mltj.Status.Conditions, mltjCondAdmitted)
	if c == nil {
		return false
	}
	if (mltj.Status.Phase == mltjPhaseSucceeded && c.Reason == mltjReasonJobComplete) ||
		(mltj.Status.Phase == mltjPhaseFailed && c.Reason == "JobFailed") {
		return true
	}
	// A controller before #703 marked a finished job Failed on a later name conflict and left Admitted as it was.
	// That job finished too, and reading it otherwise would run it again once the foreign Job went away.
	// Only for a job without restarts, whose single Job is the whole run.
	if restartable(mltj) {
		return false
	}
	synced := meta.FindStatusCondition(mltj.Status.Conditions, mltjCondSynced)
	return mltj.Status.Phase == mltjPhaseFailed && synced != nil && synced.Reason == mltjReasonConflict &&
		(c.Reason == mltjReasonJobComplete || c.Reason == "JobFailed")
}

func admittedCondition(status metav1.ConditionStatus, reason string) metav1.Condition {
	return metav1.Condition{Type: mltjCondAdmitted, Status: status, Reason: reason}
}

// WorkloadJobRefIndex indexes a Kueue Workload by every Job UID that could claim it.
//
// A cached List narrows by FIELD indexes only.
// A label selector is applied by walking the whole store, so the label lookup this replaced cost O(N) in
// the number of Workloads even when it matched immediately — measured in BenchmarkGetWorkloadForJobHit,
// which never reaches the fallback and still grew linearly.
const WorkloadJobRefIndex = ".metadata.jobRef"

// indexWorkloadByJobRef emits both claims a Workload can carry: the job-uid label and its owner references.
//
// Both go into ONE index so the lookup is a single List.
// Indexing only the label would leave the owner- reference fallback listing the entire namespace, which
// measured about 20x the label walk because it deep-copies every Workload into the result rather than
// the one it matched.
func indexWorkloadByJobRef(o client.Object) []string {
	wl, ok := o.(*kueuev1beta1.Workload)
	if !ok {
		return nil
	}
	// A Workload can be claimed by at most one Job, but the two claims are indexed separately because a
	// Workload missing the label is exactly the case the owner-reference path exists to catch.
	refs := make([]string, 0, 1+len(wl.OwnerReferences))
	if uid := wl.Labels[kueueJobUIDLabel]; uid != "" {
		refs = append(refs, uid)
	}
	for _, ref := range wl.OwnerReferences {
		if string(ref.UID) != "" {
			refs = append(refs, string(ref.UID))
		}
	}
	return refs
}

// getWorkloadForJob returns the Kueue Workload created for a Job, or nil if Kueue has not created one yet.
//
// Kueue stamps every Workload it creates with the kueue.x-k8s.io/job-uid label, so a labelled match is
// preferred.
// A Workload whose owner reference points at the Job's UID is accepted as a fallback, in case a Workload
// ever exists without the label.
//
// Both claims resolve through one indexed List.
// This lookup runs on the way in for EVERY MLTrainingJob — before Kueue has created the Workload there is
// nothing to match, which is the path that used to pay for both a full label walk and a full namespace
// list.
// With MaxConcurrentReconciles at its default of 1, a per-item cost proportional to the namespace's size
// drains the queue in O(N^2).
//
// The index lives on the manager's cache, so a client that reads through to the apiserver cannot serve this
// List: the apiserver rejects field selectors it does not define for the resource.
func (r *MLTrainingJobReconciler) getWorkloadForJob(ctx context.Context, job *batchv1.Job) (*kueuev1beta1.Workload, error) {
	var claimed kueuev1beta1.WorkloadList
	if err := r.List(ctx, &claimed, client.InNamespace(job.Namespace),
		client.MatchingFields{WorkloadJobRefIndex: string(job.UID)}); err != nil {
		return nil, fmt.Errorf("list workloads claiming job %s/%s: %w", job.Namespace, job.Name, err)
	}
	if len(claimed.Items) == 0 {
		return nil, nil
	}

	// The label is preferred over the owner reference, so the two are separated here rather than taking
	// whichever the index happened to return first.
	//
	// Within each group the OLDEST wins, by creation time and then by name.
	// List order is not a selection rule: the cache can return duplicates in either order, so "the first one"
	// made the chosen Workload — and therefore the phase written to status — depend on which way a map
	// happened to iterate.
	// Status could oscillate between two Workloads with nothing having changed.
	// Oldest-first is the same tie-break the gateway's backend ordering uses, and for the same reason: a
	// deterministic answer that does not move.
	var labelled, owned *kueuev1beta1.Workload
	for i := range claimed.Items {
		wl := &claimed.Items[i]
		if wl.Labels[kueueJobUIDLabel] == string(job.UID) {
			if labelled == nil || olderWorkload(wl, labelled) {
				labelled = wl
			}
			continue
		}
		if owned == nil || olderWorkload(wl, owned) {
			owned = wl
		}
	}

	if labelled != nil {
		// Kueue keeps one Workload per Job UID, so more than one match means that invariant was violated upstream.
		//
		// Surface it rather than silently picking one, then take the oldest so the reconcile still makes
		// progress, and so a repeated reconcile keeps choosing the same object.
		if n := countLabelled(claimed.Items, string(job.UID)); n > 1 {
			logf.FromContext(ctx).Info("multiple Kueue Workloads share one job-uid label; using the oldest",
				"job", job.Namespace+"/"+job.Name, "count", n)
		}
		return labelled, nil
	}
	return owned, nil
}

// olderWorkload orders two Workloads deterministically: by creation time, then by name.
//
// The name tie-break matters because two objects created in the same second are indistinguishable by
// timestamp alone, and metav1.Time has one-second resolution.
func olderWorkload(a, b *kueuev1beta1.Workload) bool {
	if !a.CreationTimestamp.Equal(&b.CreationTimestamp) {
		return a.CreationTimestamp.Before(&b.CreationTimestamp)
	}
	return a.Name < b.Name
}

// countLabelled reports how many Workloads carry the given Job UID in the job-uid label.
func countLabelled(items []kueuev1beta1.Workload, uid string) int {
	n := 0
	for i := range items {
		if items[i].Labels[kueueJobUIDLabel] == uid {
			n++
		}
	}
	return n
}

// setMLTJPending writes Pending and why, for a pass that holds no Job of the job's own.
func (r *MLTrainingJobReconciler) setMLTJPending(
	ctx context.Context, mltj *platformv1.MLTrainingJob, cond metav1.Condition, rendezvous *metav1.Condition,
) error {
	return r.writeMLTJPhase(ctx, mltj, mltjPhasePending, cond, nil, nil, rendezvous, false)
}

// setMLTJPhaseOfJob writes the phase read from the job's own Job, which also ends a recorded conflict.
func (r *MLTrainingJobReconciler) setMLTJPhaseOfJob(
	ctx context.Context,
	mltj *platformv1.MLTrainingJob,
	phase string,
	cond metav1.Condition,
	kueueAdmittedAt *metav1.Time,
	readyRanks *int32,
	rendezvous *metav1.Condition,
) error {
	return r.writeMLTJPhase(ctx, mltj, phase, cond, kueueAdmittedAt, readyRanks, rendezvous, true)
}

// writeMLTJPhase writes the phase and the Admitted condition to status, but only when either actually changes.
//
// lastTransitionTime is stamped only on a phase transition, not on every reconcile that finds the same phase.
func (r *MLTrainingJobReconciler) writeMLTJPhase(
	ctx context.Context,
	mltj *platformv1.MLTrainingJob,
	phase string,
	cond metav1.Condition,
	kueueAdmittedAt *metav1.Time,
	readyRanks *int32,
	rendezvous *metav1.Condition,
	jobOwned bool,
) error {
	desired := mltj.Status.DeepCopy()
	phaseChanged := desired.Phase != phase
	previousPhase := mltj.Status.Phase
	desired.Phase = phase
	desired.ObservedGeneration = mltj.Generation
	desired.ReadyRanks = readyRanks

	cond.ObservedGeneration = mltj.Generation
	meta.SetStatusCondition(&desired.Conditions, cond)

	// With the job's own Job in hand, a conflict or a refused Job on record is over.
	// Left False it would contradict the phase written beside it for as long as the object lives.
	// A pass without the Job, such as one waiting on a foreign rendezvous Service, cannot say so and leaves it.
	// RestartsExhausted is the restart path's to keep, and is left alone.
	if c := meta.FindStatusCondition(desired.Conditions, mltjCondSynced); jobOwned && c != nil &&
		(c.Reason == mltjReasonConflict || c.Reason == mltjReasonJobInvalid) {
		meta.SetStatusCondition(&desired.Conditions, metav1.Condition{
			Type: mltjCondSynced, Status: metav1.ConditionTrue, Reason: mltjReasonJobSynced,
			Message: "the Job is owned by this MLTrainingJob", ObservedGeneration: mltj.Generation,
		})
	}

	// Nil leaves whatever the condition last said; a pass that could not yet tell whose the Service is has nothing to report.
	if rendezvous != nil {
		rc := *rendezvous
		rc.ObservedGeneration = mltj.Generation
		meta.SetStatusCondition(&desired.Conditions, rc)
	}

	// How long the tenant waited between having quota and using it, recorded on the reconciles that saw each
	// end of that window and refused on the ones that did not.
	outcome := recordAdmitToRunning(desired, previousPhase, phase, kueueAdmittedAt, metav1.Now())

	if equality.Semantic.DeepEqual(mltj.Status, *desired) {
		return nil
	}

	if phaseChanged {
		now := metav1.Now()
		desired.LastTransitionTime = &now
	}

	mltj.Status = *desired
	if err := r.Status().Update(ctx, mltj); err != nil {
		return fmt.Errorf("update mltrainingjob status %s/%s to phase %s: %w", mltj.Namespace, mltj.Name, phase, err)
	}

	// Increment the phase transition counter only when the phase actually changed.
	if phaseChanged {
		mlTrainingJobPhaseTotal.WithLabelValues(phase).Inc()
	}

	// Emitted after the status write succeeds, so a series and the record it describes cannot disagree: a
	// counter incremented before a failed update would report a wait no object carries.
	switch {
	case outcome.Observed:
		mlTrainingJobAdmitToRunningSeconds.Observe(outcome.Seconds)
	case outcome.UnobservedReason != "":
		mlTrainingJobAdmitToRunningUnobservedTotal.WithLabelValues(outcome.UnobservedReason).Inc()
	}

	return nil
}

// mapWorkloadToMLTrainingJob maps a Workload event to a reconcile request for the MLTrainingJob that owns its Job.
//
// A Kueue Workload's owner reference points at the batch/v1 Job it is admitting, and that Job always shares its name with the MLTrainingJob that created it, so no further lookup is needed.
func mapWorkloadToMLTrainingJob(_ context.Context, obj client.Object) []reconcile.Request {
	for _, ref := range obj.GetOwnerReferences() {
		// Match the batch/v1 Job specifically, so a same-named owner from another API group cannot enqueue a spurious request.
		if ref.Kind == "Job" && ref.APIVersion == "batch/v1" {
			return []reconcile.Request{{Name: ref.Name, Namespace: obj.GetNamespace()}}
		}
	}
	return nil
}

// ownedConflict reports whether an object of the given name exists but is not controlled by mltj.
func (r *MLTrainingJobReconciler) ownedConflict(ctx context.Context, mltj *platformv1.MLTrainingJob, obj client.Object) (bool, error) {
	err := r.Get(ctx, types.NamespacedName{Name: mltj.Name, Namespace: mltj.Namespace}, obj)
	switch {
	case apierrors.IsNotFound(err):
		return false, nil
	case err != nil:
		return false, err
	default:
		owned, err := controlledBy(obj, mltj, r.Scheme)
		return !owned, err
	}
}

// SetupWithManager sets up the controller with the Manager.
func (r *MLTrainingJobReconciler) SetupWithManager(mgr ctrl.Manager) error {
	// context.Background() rather than a scoped context because IndexField only installs the extractor on the cache; it starts nothing that would need cancelling.
	if err := mgr.GetFieldIndexer().IndexField(
		context.Background(), &kueuev1beta1.Workload{}, WorkloadJobRefIndex, indexWorkloadByJobRef,
	); err != nil {
		return fmt.Errorf("index workloads by job ref: %w", err)
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&platformv1.MLTrainingJob{}).
		Owns(&batchv1.Job{}).
		Owns(&corev1.Service{}).
		Watches(&kueuev1beta1.Workload{}, handler.EnqueueRequestsFromMapFunc(mapWorkloadToMLTrainingJob)).
		Named("mltrainingjob").
		Complete(r)
}
