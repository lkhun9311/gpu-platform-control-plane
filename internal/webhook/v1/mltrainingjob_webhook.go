// Package v1 holds the admission webhooks for the platform v1 API.
//
// The rules here exist for one reason: the CRD schema accepts values the controller cannot act on.
// Each one closes a gap measured in internal/controller/mltrainingjob_immutable_test.go rather than a gap
// imagined from reading the types, and each rejection replaces an outcome that was silent.
package v1

import (
	"context"
	"fmt"
	"slices"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/gpuclass"
)

// +kubebuilder:webhook:path=/validate-platform-lkhun9311-github-io-v1-mltrainingjob,mutating=false,failurePolicy=fail,sideEffects=None,groups=platform.lkhun9311.github.io,resources=mltrainingjobs,verbs=create;update,versions=v1,name=vmltrainingjob.kb.io,admissionReviewVersions=v1

// MLTrainingJobValidator rejects MLTrainingJob writes the controller could not honour.
//
// It holds a client because the update rule turns on whether the owned Job already exists, and that is the
// fact that decides whether an edit can still take effect.
// Reading status.phase instead would decide the same question from a field that lags the Job it describes.
type MLTrainingJobValidator struct {
	// Reader, not client.Client.
	// Embedding the full interface put Create, Update, Delete and Patch on the exported validator's own
	// surface — an admission validator that can mutate the cluster is a wider public API than the job needs,
	// and it invites a future rule to write from inside a decision that should only read.
	// A named field also makes the dependency legible in tests: what has to be faked is one Get.
	//
	// It must be an UNCACHED reader, which is why SetupMLTrainingJobWebhookWithManager passes
	// mgr.GetAPIReader() rather than mgr.GetClient().
	// The manager's client reads through an informer cache, and a cache that has not yet seen a Job created
	// moments ago answers NotFound — not an error.
	// That answer is indistinguishable from the Job genuinely not existing, so the immutability rules below
	// would be skipped, silently, in precisely the window right after creation where an edit does the most
	// damage.
	// The error path already fails closed; this is the path that had no error to fail on.
	Reader client.Reader
}

var _ admission.Validator[*platformv1.MLTrainingJob] = &MLTrainingJobValidator{}

// mltjGroupKind names the kind in the errors this validator returns.
var mltjGroupKind = schema.GroupKind{Group: platformv1.GroupVersion.Group, Kind: "MLTrainingJob"}

// SetupMLTrainingJobWebhookWithManager registers the validator with the manager's webhook server.
func SetupMLTrainingJobWebhookWithManager(mgr ctrl.Manager) error {
	return ctrl.NewWebhookManagedBy(mgr, &platformv1.MLTrainingJob{}).
		WithValidator(newValidator(mgr)).
		Complete()
}

// newValidator picks the reader the validator runs on, and is separate from the registration above so a test
// can hold the result and check which one it got.
//
// The check that matters is an INEQUALITY against mgr.GetClient(), because asserting it equals
// mgr.GetAPIReader() only restates this line.
// The failure being guarded against is a revert to the cached client, and that is what an inequality
// catches.
// It cannot be caught any other way here: the bug needs the informer to lag behind a Create, and in envtest
// it never does, so the end-to-end spec passes under both readers.
func newValidator(mgr ctrl.Manager) *MLTrainingJobValidator {
	return &MLTrainingJobValidator{Reader: mgr.GetAPIReader()}
}

// ValidateCreate refuses a spec that could never produce a runnable Job.
func (v *MLTrainingJobValidator) ValidateCreate(
	ctx context.Context, mltj *platformv1.MLTrainingJob,
) (admission.Warnings, error) {
	errs := validateRunnable(&mltj.Spec)
	errs = append(errs, jobName(mltj)...)
	errs = append(errs, distributedName(mltj)...)
	claimErrs, err := v.distributedClaim(ctx, mltj)
	if err != nil {
		// Failing closed, for the same reason as the Job lookup on update: a check that stops applying whenever the
		// API is briefly unreachable lets through exactly what it exists to catch.
		return nil, fmt.Errorf("read the state volume claim of %s/%s: %w", mltj.Namespace, mltj.Name, err)
	}
	errs = append(errs, claimErrs...)
	classErrs, err := v.knownClass(ctx, mltj)
	if err != nil {
		return nil, fmt.Errorf("check the GPU class of %s/%s: %w", mltj.Namespace, mltj.Name, err)
	}
	errs = append(errs, classErrs...)
	if len(errs) > 0 {
		return nil, apierrors.NewInvalid(mltjGroupKind, mltj.Name, errs)
	}
	return nil, nil
}

// statedClass is the class a job asks Kueue for, or "" when it asks for none.
//
// It mirrors the condition under which the controller renders the class toleration.
// A job with no device carries no toleration, so whatever its gpuClass says is not a request.
func statedClass(spec *platformv1.MLTrainingJobSpec) string {
	if spec.GPUCount <= 0 {
		return ""
	}
	return spec.GPUClass
}

// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=resourceflavors,verbs=get;list;watch

// knownClass refuses a job that names a GPU class no ResourceFlavor defines.
//
// Such a job tolerates a taint no flavor has.
// Under a policy with class limits it fits no flavor and waits for ever, and under a plain limit it runs on whatever card is free while its spec records a class that does not exist.
// Refusing it here says so once, with the classes that do exist.
//
// The classes are read from the flavors on every create, through the same function the quota policy controller uses, so the two cannot hold different lists.
// A read error refuses the write: an unreadable list is not an empty one, and letting the job through would skip the check exactly when the API is unwell.
func (v *MLTrainingJobValidator) knownClass(ctx context.Context, mltj *platformv1.MLTrainingJob) (field.ErrorList, error) {
	class := statedClass(&mltj.Spec)
	if class == "" {
		return nil, nil
	}
	known, err := gpuclass.Known(ctx, v.Reader)
	if err != nil {
		return nil, err
	}
	if slices.Contains(known, class) {
		return nil, nil
	}
	path := field.NewPath("spec", "gpuClass")
	if len(known) == 0 {
		// NotSupported prints nothing after the value for an empty list, which would read as if the list were missing by mistake.
		return field.ErrorList{field.Invalid(path, class,
			"no ResourceFlavor on this cluster defines a GPU class; the known classes are the flavors of config/kueue/resourceflavor.yaml")}, nil
	}
	return field.ErrorList{field.NotSupported(path, class, known)}, nil
}

// jobName refuses, before any child exists, a name the job's Job could not be created under.
//
// The CR's name may be 253 characters, and the Job carries it as its own name.
// The API server labels the Job's pod template with that name, and a label value ends at 63 characters, so it refuses
// the Job on every reconcile of an object it accepted.
// Checked on create only, as the name cannot change afterwards.
func jobName(mltj *platformv1.MLTrainingJob) field.ErrorList {
	if len(mltj.Name) <= validation.LabelValueMaxLength {
		return nil
	}
	return field.ErrorList{field.Invalid(field.NewPath("metadata", "name"), mltj.Name, fmt.Sprintf(
		"must be at most %d characters: the Job created for it carries this name as a label value on its Pods",
		validation.LabelValueMaxLength))}
}

// distributedName refuses, before any child exists, a distributed job whose rendezvous Service could not be named.
//
// The CR's name is a DNS-1123 subdomain, which allows a leading digit, dots and 253 characters; the Service needs a DNS-1035 label.
// Left to the controller, the mismatch would surface as a Service create failing on every reconcile of a job the API accepted.
// Only on create, because a name cannot change and distributed cannot be added later.
// A job without distributed creates no Service, so its names keep today's rules.
//
// The suffix is spelled here rather than imported because this package imports nothing from the controller and should not start for one string; a unit test there pins the suffix the controller uses to this same spelling.
func distributedName(mltj *platformv1.MLTrainingJob) field.ErrorList {
	if mltj.Spec.Distributed == nil {
		return nil
	}
	svc := mltj.Name + "-ddp"
	// A restartable job's attempt n has a Service of its own, <name>-ddp-a<n>, and the last attempt is maxRestarts+1,
	// so its name is the longest one the job will ever need.
	if r := mltj.Spec.Distributed.MaxRestarts; r > 0 {
		svc = fmt.Sprintf("%s-ddp-a%d", mltj.Name, r+1)
	}
	if msgs := validation.IsDNS1035Label(svc); len(msgs) > 0 {
		return field.ErrorList{field.Invalid(field.NewPath("metadata", "name"), mltj.Name,
			"a distributed job's rendezvous Service "+svc+" must be a DNS-1035 label (start with a letter, no dots, at most 63 characters with its suffix): "+strings.Join(msgs, "; "))}
	}
	return nil
}

// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get

// distributedClaim refuses a distributed job whose state volume is not a claim every rank's node can mount.
//
// Ranks run on different nodes and each reads and writes the workload's checkpoints, so the claim must exist and be
// ReadWriteMany.
// It is read only for a distributed job: a single-Pod job's claim has always been left to the kubelet, where a
// missing one leaves the Pod Pending, and refusing those here would refuse jobs nothing used to refuse.
// ReadWriteMany is necessary, not sufficient: a claim that says RWX and is node-local in practice is caught by the
// restart test that reads one rank's checkpoint from another node, not by anything an admission check can see.
// On create, and on an update that changes the claim, which is possible only before the first Job.
func (v *MLTrainingJobValidator) distributedClaim(ctx context.Context, mltj *platformv1.MLTrainingJob) (field.ErrorList, error) {
	if mltj.Spec.Distributed == nil || mltj.Spec.StateVolume == nil {
		return nil, nil
	}
	path := field.NewPath("spec", "stateVolume", "claimName")
	name := mltj.Spec.StateVolume.ClaimName
	var pvc corev1.PersistentVolumeClaim
	err := v.Reader.Get(ctx, client.ObjectKey{Name: name, Namespace: mltj.Namespace}, &pvc)
	switch {
	case apierrors.IsNotFound(err):
		return field.ErrorList{field.Invalid(path, name,
			"claim not found: a distributed job's state volume must exist before the job, because every rank mounts it")}, nil
	case err != nil:
		return nil, err
	}
	if !slices.Contains(pvc.Spec.AccessModes, corev1.ReadWriteMany) {
		return field.ErrorList{field.Invalid(path, name, fmt.Sprintf(
			"a distributed job's state volume must be ReadWriteMany, because its ranks run on different nodes; this claim is %v",
			pvc.Spec.AccessModes))}, nil
	}
	// A Pending claim is accepted: under a WaitForFirstConsumer class (config/storage/storageclass.yaml) a claim binds
	// only when a rank mounts it, so requiring Bound would refuse every job on that class.
	// A Lost claim and one being deleted will never serve a rank, and a job admitted on one would hold its quota with
	// every rank unable to start.
	if pvc.Status.Phase == corev1.ClaimLost {
		return field.ErrorList{field.Invalid(path, name,
			"the claim is Lost: its volume is gone, so no rank of a distributed job could mount it")}, nil
	}
	if !pvc.DeletionTimestamp.IsZero() {
		return field.ErrorList{field.Invalid(path, name,
			"the claim is being deleted, so no rank of a distributed job could rely on it")}, nil
	}
	// The renderer mounts the claim as a filesystem (volumeMounts at mountPath); a raw block device cannot be
	// mounted that way, so every rank would fail to start (codex review r10).
	if pvc.Spec.VolumeMode != nil && *pvc.Spec.VolumeMode == corev1.PersistentVolumeBlock {
		return field.ErrorList{field.Invalid(path, name,
			"the claim is volumeMode Block; a state volume is mounted as a filesystem at mountPath, so it must be Filesystem")}, nil
	}
	return nil, nil
}

// claimName is the state volume's claim, or "" without a state volume.
func claimName(mltj *platformv1.MLTrainingJob) string {
	if mltj.Spec.StateVolume == nil {
		return ""
	}
	return mltj.Spec.StateVolume.ClaimName
}

// ValidateUpdate additionally refuses edits the controller has already stopped being able to apply.
func (v *MLTrainingJobValidator) ValidateUpdate(
	ctx context.Context, oldJob, newJob *platformv1.MLTrainingJob,
) (admission.Warnings, error) {
	// Once deletion has started, every update is allowed through.
	//
	// This validator already refuses to intercept DELETE, on the reasoning that a webhook able to refuse one
	// could strand an object nobody can remove.
	// That reasoning was right and the guard was in the wrong place: the finalizer is removed with an ordinary
	// UPDATE, so an object whose spec this validator considers unrunnable — an empty image on something
	// created before this webhook existed — could never complete the update that ends its deletion.
	// It would sit in Terminating forever, refused by the rule that exists to stop unrunnable jobs being
	// CREATED.
	//
	// Nothing is lost by allowing these.
	// The object is going away; a spec edit racing its own deletion changes nothing that will ever run, and
	// the rules below are about what a Job would do, not about cleanup.
	if !newJob.DeletionTimestamp.IsZero() {
		return nil, nil
	}

	errs := validateRunnable(&newJob.Spec)

	// Until the first Job the claim may still change, and a changed claim is held to the rule a create is.
	// An unchanged one is not read again, so a claim deleted after admission cannot block an update that ends a deletion.
	if claimName(oldJob) != claimName(newJob) {
		claimErrs, err := v.distributedClaim(ctx, newJob)
		if err != nil {
			return nil, fmt.Errorf("read the state volume claim of %s/%s: %w", newJob.Namespace, newJob.Name, err)
		}
		errs = append(errs, claimErrs...)
	}

	// The pod template is written once, when the Job is created, because a batch/v1 Job's template is
	// immutable afterwards.
	// So the question is not whether the spec changed but whether the Job exists yet: before it does, every
	// field is still free to change.
	exists, err := v.ownedJobExists(ctx, newJob)
	if err != nil {
		// Failing closed.
		// A rule that silently stopped applying whenever the API was briefly unreachable would let through
		// exactly the edits it exists to catch, and the webhook's failurePolicy is fail for the same reason.
		return nil, fmt.Errorf("check whether the owned job exists for %s/%s: %w", newJob.Namespace, newJob.Name, err)
	}
	// A restartable job has no Job between two attempts, and a recorded attempt is what still says one started: the
	// controller records the first before creating any Job, so there is no moment a run exists and this is false.
	// It is read from the stored object, which a client cannot rewrite through this update.
	if exists || len(oldJob.Status.Attempts) > 0 {
		errs = append(errs, bakedFieldEdits(&oldJob.Spec, &newJob.Spec)...)
	} else if statedClass(&oldJob.Spec) != statedClass(&newJob.Spec) {
		// A class is checked when it is first stated or changed, and not on every update.
		// The update that removes a finalizer must still pass after the class's flavor is gone.
		// Once the Job exists the class and the device count are both frozen above, so only this branch can change it.
		classErrs, err := v.knownClass(ctx, newJob)
		if err != nil {
			return nil, fmt.Errorf("check the GPU class of %s/%s: %w", newJob.Namespace, newJob.Name, err)
		}
		errs = append(errs, classErrs...)
	}

	if len(errs) > 0 {
		return nil, apierrors.NewInvalid(mltjGroupKind, newJob.Name, errs)
	}
	return nil, nil
}

// ValidateDelete allows every delete.
//
// Teardown is the finalizer's business, and a webhook that could refuse a delete would be able to strand an
// object no one can remove.
func (v *MLTrainingJobValidator) ValidateDelete(
	_ context.Context, _ *platformv1.MLTrainingJob,
) (admission.Warnings, error) {
	return nil, nil
}

// validateRunnable rejects values the CRD schema admits and no Job could run with.
//
// +required means the field is PRESENT, not that it holds anything, so both of these arrive as empty
// strings through a schema that considers them valid.
func validateRunnable(spec *platformv1.MLTrainingJobSpec) field.ErrorList {
	var errs field.ErrorList
	specPath := field.NewPath("spec")

	if strings.TrimSpace(spec.Image) == "" {
		errs = append(errs, field.Required(specPath.Child("image"),
			"a training image is required; the Job would otherwise be created around a container that can never start"))
	}
	if strings.TrimSpace(spec.Queue) == "" {
		errs = append(errs, field.Required(specPath.Child("queue"),
			"a Kueue LocalQueue name is required; without one the workload is never admitted and the job waits forever"))
	}
	return errs
}

// bakedFieldEdits reports edits to the fields the owned Job's pod template was built from.
//
// Refusing these is what makes the edit visible.
// Permitting them is not permissive — the write is stored, the next reconcile succeeds, and the running Job
// keeps the old value, so the API and the cluster disagree with nothing anywhere reporting it.
// A rejection at this point says plainly that the change cannot be applied, which is the outcome the user
// can act on.
func bakedFieldEdits(oldSpec, newSpec *platformv1.MLTrainingJobSpec) field.ErrorList {
	var errs field.ErrorList
	specPath := field.NewPath("spec")

	const because = "the owned Job exists and its pod template is immutable; delete and recreate the MLTrainingJob to change this"

	if oldSpec.Image != newSpec.Image {
		errs = append(errs, field.Invalid(specPath.Child("image"), newSpec.Image, because))
	}
	if oldSpec.GPUClass != newSpec.GPUClass {
		errs = append(errs, field.Invalid(specPath.Child("gpuClass"), newSpec.GPUClass, because))
	}
	if oldSpec.GPUCount != newSpec.GPUCount {
		errs = append(errs, field.Invalid(specPath.Child("gpuCount"), newSpec.GPUCount, because))
	}
	if !slices.Equal(oldSpec.Command, newSpec.Command) {
		errs = append(errs, field.Invalid(specPath.Child("command"), newSpec.Command, because))
	}
	// Completions is immutable on a batch/v1 Job and parallelism is not, which is a distinction the reconciler
	// does not make: it writes both on every pass.
	// Verified against a real apiserver rather than assumed — parallelism goes from 2 to 4 without complaint,
	// and completions is refused with "field is immutable".
	//
	// So an edit here was stored and then failed on every reconcile afterwards, indefinitely, and what the
	// user saw was a controller erroring about an object they had successfully updated.
	if oldSpec.Completions != newSpec.Completions {
		errs = append(errs, field.Invalid(specPath.Child("completions"), newSpec.Completions,
			"completions is immutable on the owned Job; delete and recreate the MLTrainingJob to change it"))
	}
	// Queue is not part of the pod template, so it needs its own sentence: the reconciler copies the desired
	// labels — including Kueue's queue-name label — onto the live Job on every pass, and Kueue's own webhook
	// refuses that label being changed on a Job it has already admitted.
	// Without this rule the edit is stored happily and then fails on every reconcile afterwards, which
	// surfaces as a controller error loop about an object the user believes they successfully updated.
	if oldSpec.Queue != newSpec.Queue {
		errs = append(errs, field.Invalid(specPath.Child("queue"), newSpec.Queue,
			"the owned Job is already admitted under queue "+oldSpec.Queue+
				"; delete and recreate the MLTrainingJob to move it"))
	}
	// The state volume is built into the pod template, so an edit after the Job exists is stored and then
	// has no effect on anything that runs -- the silent outcome every rule above replaces with a rejection.
	//
	// Compared by VALUE, not by pointer.
	// Two specs naming the same claim at the same path describe the same Pod, and comparing addresses would
	// refuse an update that changed nothing at all.
	if describeStateVolume(oldSpec.StateVolume) != describeStateVolume(newSpec.StateVolume) {
		errs = append(errs, field.Invalid(specPath.Child("stateVolume"),
			describeStateVolume(newSpec.StateVolume), because))
	}
	return errs
}

// describeStateVolume renders a state volume for comparison and for the message a human reads.
//
// One function serving both so they cannot disagree: a comparison reporting a difference while the error
// printed identical text either side would be an unanswerable rejection.
func describeStateVolume(sv *platformv1.StateVolume) string {
	if sv == nil {
		return "none"
	}
	return fmt.Sprintf("claim %s at %s", sv.ClaimName, sv.MountPath)
}

// ownedJobExists reports whether the reconciler has already created this MLTrainingJob's Job.
//
// The Job carries the MLTrainingJob's own name in its namespace, so this is a single Get rather than a list.
// A Job of that name owned by something else still counts: the reconciler refuses to adopt it and the
// template is not this object's to change either way.
func (v *MLTrainingJobValidator) ownedJobExists(ctx context.Context, mltj *platformv1.MLTrainingJob) (bool, error) {
	var job batchv1.Job
	err := v.Reader.Get(ctx, client.ObjectKey{Name: mltj.Name, Namespace: mltj.Namespace}, &job)
	switch {
	case err == nil:
		return true, nil
	case apierrors.IsNotFound(err):
		return false, nil
	default:
		return false, err
	}
}
