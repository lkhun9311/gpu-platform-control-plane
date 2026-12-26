package controller

import (
	"context"
	"fmt"
	"slices"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/modelfetch"
)

// The platform downloads a tenant's model in an init container, because the tenant names the engine's image and so owns whatever the engine's container can read.
// docs/22_MODEL_ARTIFACT_ACCESS.md says who holds what, and what the object store refuses.
const (
	// modelReaderName is the ServiceAccount a downloading Pod runs as, and the Secret beside it.
	// The tenant bundle makes the ServiceAccount, and an administrator writes the Secret and gives the reader its right in the store.
	modelReaderName = "model-reader"

	// modelFetchName is the init container.
	// Only this controller renders one of this name, so it also marks a Pod template whose identity and volumes are this controller's to take back.
	modelFetchName = "model-fetch"

	// modelDir is where the downloader writes the model and the engine reads it.
	modelDir = "/model"

	modelVolume      = "model"
	modelTokenVolume = "model-store-token"
	modelTokenDir    = "/var/run/model-store"

	// roleAnnotation on a ServiceAccount makes EKS's identity webhook mount a token into every container of its Pods.
	roleAnnotation = "eks.amazonaws.com/role-arn"

	// skipContainersAnnotation on a Pod names containers that webhook leaves alone.
	skipContainersAnnotation = "eks.amazonaws.com/skip-containers"

	infdReasonModelFetchUnavailable = "ModelFetchUnavailable"
	infdReasonModelReaderMissing    = "ModelReaderMissing"
	infdReasonModelReaderExposed    = "ModelReaderExposed"
	infdReasonModelFetchRefused     = "ModelFetchRefused"
	infdReasonModelFetchFailed      = "ModelFetchFailed"

	// modelFetchTries is after how many failures a download counts as one that will not mend itself.
	// The kubelet starts the container again by itself, and Degraded ends the watch of a release as failed.
	modelFetchTries = 3

	// modelFetchPoll is how soon an engine that is not Ready is looked at again.
	// An init container that fails changes nothing on the Deployment, so no watch says so.
	modelFetchPoll = 10 * time.Second
)

// fetchesModel reports whether the platform downloads this deployment's model.
func fetchesModel(infd *platformv1.InferenceDeployment) bool {
	return infd.Spec.Model.ManifestSHA256 != ""
}

// modelFetchBlocked names what keeps a download from working before any Pod is made, or returns an empty reason.
func (r *InferenceDeploymentReconciler) modelFetchBlocked(ctx context.Context, infd *platformv1.InferenceDeployment) (reason, message string, err error) {
	if !fetchesModel(infd) {
		return "", "", nil
	}
	if r.ModelFetchImage == "" {
		return infdReasonModelFetchUnavailable,
			"spec.model.manifestSHA256 asks the platform to download the model, and this operator runs without --model-fetch-image", nil
	}
	var sa corev1.ServiceAccount
	err = r.apiReader().Get(ctx, types.NamespacedName{Namespace: infd.Namespace, Name: modelReaderName}, &sa)
	if apierrors.IsNotFound(err) {
		return infdReasonModelReaderMissing, fmt.Sprintf(
			"namespace %s has no ServiceAccount %s, which the tenant bundle makes and an administrator gives a right in the object store", infd.Namespace, modelReaderName), nil
	}
	if err != nil {
		return "", "", fmt.Errorf("get serviceaccount %s/%s: %w", infd.Namespace, modelReaderName, err)
	}
	if sa.Annotations[roleAnnotation] != "" {
		return infdReasonModelReaderExposed, fmt.Sprintf(
			"ServiceAccount %s carries the annotation %s, which makes EKS mount its token into every container, the engine's included; "+
				"name the role as AWS_ROLE_ARN in the Secret %s instead", modelReaderName, roleAnnotation, modelReaderName), nil
	}
	return "", "", nil
}

// refuseModelFetch reports a download that cannot work and renders nothing, except that the engines can still be given up.
func (r *InferenceDeploymentReconciler) refuseModelFetch(ctx context.Context, infd *platformv1.InferenceDeployment, svcConflict bool) (ctrl.Result, bool, error) {
	reason, message, err := r.modelFetchBlocked(ctx, infd)
	if err != nil || reason == "" {
		return ctrl.Result{}, false, err
	}
	// An operator started without the flag must not keep a tenant from scaling its engines down.
	if err := r.shrinkRefused(ctx, infd); err != nil {
		return ctrl.Result{}, true, err
	}
	res, err := r.refuse(ctx, infd, svcConflict, reason, message)
	return res, true, err
}

// setModelFetch renders the download onto a Pod template whose container was just rendered, or takes back what an earlier rendering put there.
func (r *InferenceDeploymentReconciler) setModelFetch(infd *platformv1.InferenceDeployment, dep *appsv1.Deployment) {
	pod := &dep.Spec.Template.Spec
	if slices.ContainsFunc(pod.InitContainers, func(c corev1.Container) bool { return c.Name == modelFetchName }) {
		pod.InitContainers = nil
		// The API server keeps the deprecated name equal, so both are written.
		pod.ServiceAccountName, pod.DeprecatedServiceAccount, pod.AutomountServiceAccountToken = "", "", nil
		pod.Volumes = slices.DeleteFunc(pod.Volumes, func(v corev1.Volume) bool { return v.Name == modelVolume || v.Name == modelTokenVolume })
		if len(pod.Volumes) == 0 {
			pod.Volumes = nil
		}
		delete(dep.Spec.Template.Annotations, skipContainersAnnotation)
		if len(dep.Spec.Template.Annotations) == 0 {
			dep.Spec.Template.Annotations = nil
		}
	}
	if !fetchesModel(infd) {
		return
	}
	pod.ServiceAccountName, pod.DeprecatedServiceAccount = modelReaderName, modelReaderName
	// The one token of this Pod is mounted by name below, so a ServiceAccount somebody turned automounting on for adds none.
	pod.AutomountServiceAccountToken = new(false)
	pod.InitContainers = []corev1.Container{{
		Name:  modelFetchName,
		Image: r.ModelFetchImage,
		Args:  []string{"--uri=" + infd.Spec.Model.StorageURI, "--manifest-sha256=" + infd.Spec.Model.ManifestSHA256, "--dir=" + modelDir},
		// Required and not optional: without the Secret the Pod says so, and no request goes out unsigned.
		EnvFrom: []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{Name: modelReaderName}}},
		Env:     []corev1.EnvVar{{Name: modelfetch.TokenFileVar, Value: modelTokenDir + "/token"}},
		VolumeMounts: []corev1.VolumeMount{
			{Name: modelVolume, MountPath: modelDir},
			{Name: modelTokenVolume, MountPath: modelTokenDir, ReadOnly: true},
		},
		// It streams to the disk, so its own memory does not grow with the model.
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("64Mi")},
			Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("512Mi")},
		},
		SecurityContext: &corev1.SecurityContext{
			AllowPrivilegeEscalation: new(false), ReadOnlyRootFilesystem: new(true), RunAsNonRoot: new(true),
			Capabilities:   &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
			SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		},
	}}
	pod.Volumes = append(pod.Volumes,
		corev1.Volume{Name: modelVolume, EmptyDir: &corev1.EmptyDirVolumeSource{}},
		// Useful only to AWS's token service, and only where the Secret names a role; elsewhere nothing accepts it.
		// The mode and the lifetime are the API server's defaults, written out so that a rendering equals the stored copy.
		corev1.Volume{Name: modelTokenVolume, Projected: &corev1.ProjectedVolumeSource{
			DefaultMode: new(int32(0o644)),
			Sources: []corev1.VolumeProjection{{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{
				Audience: "sts.amazonaws.com", ExpirationSeconds: new(int64(3600)), Path: "token"}}},
		}})
	if dep.Spec.Template.Annotations == nil {
		dep.Spec.Template.Annotations = map[string]string{}
	}
	// modelFetchBlocked refuses an annotated ServiceAccount, but one annotated later would still reach the Pods this template goes on to make.
	dep.Spec.Template.Annotations[skipContainersAnnotation] = pod.Containers[0].Name
	for i := range pod.Containers {
		pod.Containers[i].VolumeMounts = append(pod.Containers[i].VolumeMounts, corev1.VolumeMount{Name: modelVolume, MountPath: modelDir, ReadOnly: true})
	}
}

// enginePath is what the engine is told to load: the downloaded files, or the address as the spec gives it.
func enginePath(infd *platformv1.InferenceDeployment) string {
	if fetchesModel(infd) {
		return modelDir
	}
	return infd.Spec.Model.StorageURI
}

// modelFetchFailure is why a model did not arrive.
type modelFetchFailure struct {
	reason, message string
	// settled is false for a failure that the next try of the same Pod may mend.
	settled bool
}

// modelFetchProblem reads from the newest Pod of dep's current template why its model did not arrive, or returns nil.
//
// Until the Deployment controller has made that template's first Pod, the newest engine Pod is one of an earlier spec.
// Its failure may be the very thing the current spec corrects, so only the ReplicaSet of the current template is asked.
func (r *InferenceDeploymentReconciler) modelFetchProblem(ctx context.Context, infd *platformv1.InferenceDeployment, dep *appsv1.Deployment) (*modelFetchFailure, error) {
	var sets appsv1.ReplicaSetList
	if err := r.apiReader().List(ctx, &sets, client.InNamespace(infd.Namespace), client.MatchingLabels{instanceLabel: infd.Name}); err != nil {
		return nil, fmt.Errorf("list the replicasets of %s/%s: %w", infd.Namespace, infd.Name, err)
	}
	i := slices.IndexFunc(sets.Items, func(rs appsv1.ReplicaSet) bool { return metav1.IsControlledBy(&rs, dep) && rendersTemplate(&rs, dep) })
	if i < 0 {
		return nil, nil
	}
	var pods corev1.PodList
	if err := r.apiReader().List(ctx, &pods, client.InNamespace(infd.Namespace), client.MatchingLabels{instanceLabel: infd.Name}); err != nil {
		return nil, fmt.Errorf("list the engine pods of %s/%s: %w", infd.Namespace, infd.Name, err)
	}
	var newest *corev1.Pod
	for j := range pods.Items {
		p := &pods.Items[j]
		if p.DeletionTimestamp == nil && metav1.IsControlledBy(p, &sets.Items[i]) &&
			(newest == nil || newest.CreationTimestamp.Before(&p.CreationTimestamp)) {
			newest = p
		}
	}
	if newest == nil {
		return nil, nil
	}
	for j := range newest.Status.InitContainerStatuses {
		if st := &newest.Status.InitContainerStatuses[j]; st.Name == modelFetchName {
			return readModelFetch(st), nil
		}
	}
	return nil, nil
}

// rendersTemplate reports whether rs was made from dep's template as it is now, which its hash label is the one addition to.
func rendersTemplate(rs *appsv1.ReplicaSet, dep *appsv1.Deployment) bool {
	made := rs.Spec.Template.DeepCopy()
	delete(made.Labels, appsv1.DefaultDeploymentUniqueLabelKey)
	return equality.Semantic.DeepEqual(made, &dep.Spec.Template)
}

// reportModelFetch puts a download that failed into the phase and the condition, and sees that an engine waiting for its model is looked at again.
func (r *InferenceDeploymentReconciler) reportModelFetch(ctx context.Context, infd *platformv1.InferenceDeployment, dep *appsv1.Deployment,
	phase string, cond metav1.Condition, requeue time.Duration) (string, metav1.Condition, time.Duration, error) {
	if !fetchesModel(infd) || cond.Status == metav1.ConditionTrue {
		return phase, cond, requeue, nil
	}
	failure, err := r.modelFetchProblem(ctx, infd, dep)
	if err != nil {
		return phase, cond, requeue, err
	}
	if failure != nil {
		cond.Reason, cond.Message = failure.reason, failure.message
		// An engine of the earlier rendering that still serves, under a surge, is not degraded by the new one's failure.
		if failure.settled && dep.Status.ReadyReplicas == 0 {
			phase = infdPhaseDegraded
		}
	}
	if requeue == 0 || modelFetchPoll < requeue {
		requeue = modelFetchPoll
	}
	return phase, cond, requeue, nil
}

// readModelFetch turns the downloader's state into a failure; one at its first try, or done, has none.
func readModelFetch(st *corev1.ContainerStatus) *modelFetchFailure {
	if w := st.State.Waiting; w != nil {
		switch w.Reason {
		// The kubelet goes on trying, and the Deployment's progress deadline ends the wait for what never comes.
		case "CreateContainerConfigError", "ErrImagePull", "ImagePullBackOff", "InvalidImageName":
			return &modelFetchFailure{reason: infdReasonModelFetchFailed, message: fmt.Sprintf("the model downloader cannot start: %s: %s", w.Reason, w.Message)}
		}
	}
	// Between two tries and during the next one the last end still stands, so the answer does not come and go.
	end := st.State.Terminated
	if end == nil {
		end = st.LastTerminationState.Terminated
	}
	switch {
	case end == nil || end.ExitCode == 0:
		return nil
	case end.ExitCode == modelfetch.ExitRefused:
		return &modelFetchFailure{infdReasonModelFetchRefused, end.Message, true}
	}
	f := &modelFetchFailure{infdReasonModelFetchFailed, end.Message, false}
	// The restarts count the tries after the first, and the last of them may still be running.
	failed := st.RestartCount
	if st.State.Running == nil {
		failed++
	}
	f.settled = failed >= modelFetchTries
	if f.message == "" {
		// One that was killed, for its memory or its disk, had no time to say anything.
		f.message = fmt.Sprintf("the model downloader ended with exit code %d %s", end.ExitCode, end.Reason)
	}
	return f
}
