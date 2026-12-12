package controller

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// The refusals are the only part of the HoldCap contract the cluster keeps on its own, so each is driven through a
// real apiserver rather than read off the markers.
var _ = Describe("InferenceDeployment HoldCap validation", func() {
	ctx := context.Background()
	const rev = "aa8e72537993ba99e69dfaafa59ed015b17504d1"
	const ns = "holdcap-validation"

	BeforeEach(func() {
		err := k8sClient.Create(ctx, &corev1.Namespace{Name: ns})
		if err != nil {
			Expect(client.IgnoreAlreadyExists(err)).To(Succeed())
		}
	})
	AfterEach(func() {
		Expect(k8sClient.DeleteAllOf(ctx, &platformv1.InferenceDeployment{}, client.InNamespace(ns))).To(Succeed())
	})

	holdCap := func(name string) *platformv1.InferenceDeployment {
		return &platformv1.InferenceDeployment{
			Name: name, Namespace: ns,
			Spec: platformv1.InferenceDeploymentSpec{
				Model:    platformv1.InferenceModel{Name: "qwen", StorageURI: "hf://Qwen/Qwen2.5-3B-Instruct"},
				Image:    platformv1.VLLMV0271Image,
				GPUCount: 1,
				Replicas: 1,
				Engine: &platformv1.InferenceEngine{VLLM: &platformv1.VLLMEngine{
					Profile: platformv1.VLLMProfileV0271A10G, ModelRevision: rev}},
				Admission: &platformv1.InferenceAdmission{
					Mode: platformv1.AdmissionModeHoldCap, MaxHold: &metav1.Duration{Duration: 25 * time.Second}},
			},
		}
	}
	refused := func(obj *platformv1.InferenceDeployment, message string) {
		err := k8sClient.Create(ctx, obj)
		Expect(err).To(HaveOccurred(), "the apiserver accepted an object the rule exists to refuse")
		Expect(err.Error()).To(ContainSubstring(message))
	}
	createSample := func(file, name string) error {
		raw, err := os.ReadFile(filepath.Join("..", "..", "config", "samples", file))
		Expect(err).NotTo(HaveOccurred())
		var obj map[string]any
		Expect(yaml.Unmarshal(raw, &obj)).To(Succeed())
		u := &unstructured.Unstructured{Object: obj}
		u.SetNamespace(ns)
		u.SetName(name)
		return k8sClient.Create(ctx, u)
	}

	It("accepts the measured configuration", func() {
		Expect(k8sClient.Create(ctx, holdCap("accepted"))).To(Succeed())
	})

	// The digest is what was measured; the registry is only where it is pulled from, and the ECR mirror keeps pulls off the NAT.
	It("accepts the same digest from a mirror", func() {
		o := holdCap("mirror")
		o.Spec.Image = "123456789012.dkr.ecr.ap-northeast-2.amazonaws.com/mirror/vllm-openai@" + platformv1.VLLMV0271Digest
		Expect(k8sClient.Create(ctx, o)).To(Succeed())
	})

	It("refuses HoldCap without an engine it renders", func() {
		o := holdCap("no-engine")
		o.Spec.Engine = nil
		refused(o, "HoldCap requires spec.engine")
	})

	It("refuses HoldCap without a hold, and a hold without HoldCap", func() {
		o := holdCap("no-hold")
		o.Spec.Admission.MaxHold = nil
		refused(o, "maxHold is set exactly when")
		o = holdCap("hold-off")
		o.Spec.Admission.Mode = platformv1.AdmissionModeOff
		refused(o, "maxHold is set exactly when")
	})

	It("refuses a hold outside the measured range", func() {
		for _, d := range []time.Duration{500 * time.Millisecond, 26 * time.Second} {
			o := holdCap("hold-range")
			o.Spec.Admission.MaxHold = &metav1.Duration{Duration: d}
			refused(o, "between 1s and 25s")
		}
	})

	It("refuses HoldCap on more than one replica", func() {
		o := holdCap("two-replicas")
		o.Spec.Replicas = 2
		refused(o, "replicas at most 1")
	})

	// gpuCount 0 would render nvidia.com/gpu: 0 for a vLLM container, and 2 is not the profile.
	It("refuses an engine on anything but one GPU, with or without HoldCap", func() {
		for _, n := range []int32{0, 2} {
			o := holdCap("gpus")
			o.Spec.Admission = nil
			o.Spec.GPUCount = n
			refused(o, "requires gpuCount 1")
		}
	})

	// Surge serves two engines while it rolls out, which is the one thing the cap may never do.
	// Mutation that turns this red: delete the Surge-HoldCap XValidation rule and regenerate the CRD.
	It("refuses engine.rollout Surge under HoldCap, and accepts it without", func() {
		o := holdCap("surge-cap")
		o.Spec.Engine.Rollout = platformv1.EngineRolloutSurge
		refused(o, "engine.rollout Surge refuses admission.mode HoldCap")
		o = holdCap("surge-off")
		o.Spec.Admission = nil
		o.Spec.Engine.Rollout = platformv1.EngineRolloutSurge
		Expect(k8sClient.Create(ctx, o)).To(Succeed())
		o = holdCap("recreate-cap")
		o.Spec.Engine.Rollout = platformv1.EngineRolloutRecreate
		Expect(k8sClient.Create(ctx, o)).To(Succeed())
	})

	// Turning HoldCap on later is an update, which the same rule must refuse, or the cap would be asked of a surging engine.
	It("refuses turning HoldCap on for an engine that surges", func() {
		o := holdCap("surge-then-cap")
		capped := o.Spec.Admission
		o.Spec.Admission = nil
		o.Spec.Engine.Rollout = platformv1.EngineRolloutSurge
		Expect(k8sClient.Create(ctx, o)).To(Succeed())
		o.Spec.Admission = capped
		err := k8sClient.Update(ctx, o)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("engine.rollout Surge refuses admission.mode HoldCap"))
	})

	// Mutation that turns this red: delete the Surge-KServe XValidation rule and regenerate the CRD.
	It("refuses engine.rollout Surge on the KServe backend", func() {
		o := holdCap("surge-kserve")
		o.Spec.Admission = nil
		o.Spec.Backend = platformv1.BackendKServe
		o.Spec.Engine.Rollout = platformv1.EngineRolloutSurge
		refused(o, "engine.rollout Surge refuses backend KServe")
	})

	It("refuses a rollout it does not know", func() {
		o := holdCap("rollout-unknown")
		o.Spec.Admission = nil
		o.Spec.Engine.Rollout = "RollingUpdate"
		refused(o, "spec.engine.rollout")
	})

	It("refuses an engine whose model is not on the Hub", func() {
		o := holdCap("s3-model")
		o.Spec.Model.StorageURI = "s3://models/qwen"
		refused(o, "hf://<org>/<repo>")
	})

	// With engine set the controller renders spec.image, so a different digest would run an unmeasured engine.
	It("refuses an engine on any image but the pinned digest", func() {
		for _, img := range []string{"vllm/vllm-openai:v0.27.1", "vllm/vllm-openai@sha256:" + "00" + platformv1.VLLMV0271Digest[9:]} {
			o := holdCap("other-image")
			o.Spec.Image = img
			refused(o, "pinned to the vLLM v0.27.1 digest")
		}
	})

	It("refuses a model revision that is not a commit", func() {
		o := holdCap("short-rev")
		o.Spec.Engine.VLLM.ModelRevision = "main"
		refused(o, "modelRevision")
	})

	// HoldCap was measured with prefix caching off, so the profile that turns it on cannot carry it.
	It("refuses HoldCap on the prefix-cache profile and accepts the profile without it", func() {
		o := holdCap("holdcap-prefix")
		o.Spec.Engine.VLLM.Profile = platformv1.VLLMProfileV0271A10GPrefixCache
		refused(o, "HoldCap requires engine profile v0.27.1-a10g")
		o = holdCap("prefix-off")
		o.Spec.Engine.VLLM.Profile = platformv1.VLLMProfileV0271A10GPrefixCache
		o.Spec.Admission = nil
		Expect(k8sClient.Create(ctx, o)).To(Succeed())
	})

	// The routing 2x2 study's second engine setting is a profile of its own, so the CRD must take it, and HoldCap,
	// measured at a step budget of 512 with caching off, must stay off it.
	// Mutation that turns this red: drop the profile from the enum marker, or let the HoldCap rule name it.
	It("accepts the 2048-token prefix-cache profile with a routing policy and refuses HoldCap on it", func() {
		o := holdCap("holdcap-mbt2048")
		o.Spec.Engine.VLLM.Profile = platformv1.VLLMProfileV0271A10GPrefixCacheMBT2048
		refused(o, "HoldCap requires engine profile v0.27.1-a10g")
		o = holdCap("pending-mbt2048")
		o.Spec.Engine.VLLM.Profile = platformv1.VLLMProfileV0271A10GPrefixCacheMBT2048
		o.Spec.Admission = nil
		o.Spec.Routing = &platformv1.InferenceRouting{Policy: platformv1.RoutingPolicyPendingPrefill}
		Expect(k8sClient.Create(ctx, o)).To(Succeed())
	})

	// The co-host profiles are what a release canary runs beside its stable on one card, so the CRD must take both.
	// HoldCap was measured on a whole card, so it must stay off them.
	// Mutation that turns this red: drop either profile from the enum, or let the HoldCap rule name it.
	It("accepts both co-host profiles and refuses HoldCap on them", func() {
		for i, profile := range []string{platformv1.VLLMProfileV0271A10GCohost, platformv1.VLLMProfileV0271A10GCohostSeqs2} {
			o := holdCap(fmt.Sprintf("holdcap-cohost-%d", i))
			o.Spec.Engine.VLLM.Profile = profile
			refused(o, "HoldCap requires engine profile v0.27.1-a10g")
			o = holdCap(fmt.Sprintf("cohost-%d", i))
			o.Spec.Engine.VLLM.Profile = profile
			o.Spec.Admission = nil
			Expect(k8sClient.Create(ctx, o)).To(Succeed())
		}
	})

	experimental := func(name, async string) *platformv1.InferenceDeployment {
		o := holdCap(name)
		o.Spec.Admission = nil
		o.Spec.Engine.VLLM.Profile = platformv1.VLLMProfileExperimentalA10G
		o.Spec.Engine.VLLM.Experimental = &platformv1.VLLMExperimental{
			Release: platformv1.VLLMReleaseV0271, AsyncScheduling: async}
		return o
	}

	// The engine-version study needs both async-scheduling arms on a reviewed release, from Docker Hub or the mirror.
	It("accepts the experimental profile on a reviewed release with either async choice", func() {
		Expect(k8sClient.Create(ctx, experimental("exp-on", platformv1.AsyncSchedulingEnabled))).To(Succeed())
		Expect(k8sClient.Create(ctx, experimental("exp-off", platformv1.AsyncSchedulingDisabled))).To(Succeed())
		o := experimental("exp-mirror", platformv1.AsyncSchedulingEnabled)
		o.Spec.Image = "123456789012.dkr.ecr.ap-northeast-2.amazonaws.com/mirror/vllm-openai@" + platformv1.VLLMV0271Digest
		Expect(k8sClient.Create(ctx, o)).To(Succeed())
	})

	// The version study's arms B and C run v0.32.0 with each async choice, on its own digest.
	It("accepts v0.32.0 on its reviewed digest with either async choice", func() {
		for _, async := range []string{platformv1.AsyncSchedulingEnabled, platformv1.AsyncSchedulingDisabled} {
			o := experimental("exp-v0320-"+strings.ToLower(async), async)
			o.Spec.Engine.VLLM.Experimental.Release = platformv1.VLLMReleaseV0320
			o.Spec.Image = platformv1.VLLMV0320Image
			Expect(k8sClient.Create(ctx, o)).To(Succeed())
		}
	})

	// Each release was reviewed against one image, so a release on the other release's digest would render flags nobody checked there.
	It("refuses a reviewed release on the other reviewed release's digest", func() {
		o := experimental("exp-v0320-on-v0271", platformv1.AsyncSchedulingEnabled)
		o.Spec.Engine.VLLM.Experimental.Release = platformv1.VLLMReleaseV0320
		refused(o, "digest reviewed for its release")
		o = experimental("exp-v0271-on-v0320", platformv1.AsyncSchedulingEnabled)
		o.Spec.Image = platformv1.VLLMV0320Image
		refused(o, "digest reviewed for its release")
	})

	// A digest the release was not reviewed against may spell its flags differently, so the pair is pinned together.
	It("refuses the experimental profile on any image but its release's digest", func() {
		for _, img := range []string{"vllm/vllm-openai:v0.27.1", "vllm/vllm-openai@sha256:" + "00" + platformv1.VLLMV0271Digest[9:]} {
			o := experimental("exp-image", platformv1.AsyncSchedulingEnabled)
			o.Spec.Image = img
			refused(o, "digest reviewed for its release")
		}
	})

	It("refuses a release or an async choice nobody reviewed", func() {
		o := experimental("exp-release", platformv1.AsyncSchedulingEnabled)
		o.Spec.Engine.VLLM.Experimental.Release = "v0.28.0"
		refused(o, "spec.engine.vllm.experimental.release")
		o = experimental("exp-async", "")
		refused(o, "spec.engine.vllm.experimental.asyncScheduling")
		o = experimental("exp-async-true", "true")
		refused(o, "spec.engine.vllm.experimental.asyncScheduling")
	})

	// A validated profile carrying experimental would read as measured while naming an unmeasured choice.
	It("refuses experimental without the experimental profile, and the profile without it", func() {
		o := experimental("exp-validated", platformv1.AsyncSchedulingEnabled)
		o.Spec.Engine.VLLM.Profile = platformv1.VLLMProfileV0271A10G
		refused(o, "experimental is set exactly when profile is experimental-a10g")
		o = experimental("exp-missing", platformv1.AsyncSchedulingEnabled)
		o.Spec.Engine.VLLM.Experimental = nil
		refused(o, "experimental is set exactly when profile is experimental-a10g")
	})

	// HoldCap was measured on v0.27.1-a10g only, and async scheduling with the same release is still a different engine.
	It("refuses HoldCap on the experimental profile, whatever its async choice", func() {
		for _, async := range []string{platformv1.AsyncSchedulingEnabled, platformv1.AsyncSchedulingDisabled} {
			o := experimental("exp-holdcap", async)
			o.Spec.Admission = &platformv1.InferenceAdmission{
				Mode: platformv1.AdmissionModeHoldCap, MaxHold: &metav1.Duration{Duration: 25 * time.Second}}
			refused(o, "HoldCap requires engine profile v0.27.1-a10g")
		}
	})

	It("accepts the four routing policies and refuses any other", func() {
		for _, p := range []string{platformv1.RoutingPolicyRoundRobin, platformv1.RoutingPolicyLeastQueue, platformv1.RoutingPolicyPrefixAffinity, platformv1.RoutingPolicyPendingPrefill} {
			o := holdCap("routing-" + strings.ToLower(p))
			o.Spec.Admission = nil
			o.Spec.Routing = &platformv1.InferenceRouting{Policy: p}
			Expect(k8sClient.Create(ctx, o)).To(Succeed())
		}
		o := holdCap("routing-random")
		o.Spec.Admission = nil
		o.Spec.Routing = &platformv1.InferenceRouting{Policy: "Random"}
		refused(o, "spec.routing.policy")
	})

	// The prefix the gateway remembers is cached on whichever engine the Service picked, so a second engine halves what it buys.
	It("refuses PrefixAffinity on more than one replica and keeps the other policies there", func() {
		o := holdCap("affinity-two")
		o.Spec.Admission = nil
		o.Spec.Replicas = 2
		o.Spec.Routing = &platformv1.InferenceRouting{Policy: platformv1.RoutingPolicyPrefixAffinity}
		refused(o, "PrefixAffinity requires replicas at most 1")
		o = holdCap("pending-two")
		o.Spec.Admission = nil
		o.Spec.Replicas = 2
		o.Spec.Routing = &platformv1.InferenceRouting{Policy: platformv1.RoutingPolicyPendingPrefill}
		refused(o, "PendingPrefill requires replicas at most 1")
		for _, p := range []string{platformv1.RoutingPolicyRoundRobin, platformv1.RoutingPolicyLeastQueue} {
			o := holdCap("two-" + strings.ToLower(p))
			o.Spec.Admission = nil
			o.Spec.Replicas = 2
			o.Spec.Routing = &platformv1.InferenceRouting{Policy: p}
			Expect(k8sClient.Create(ctx, o)).To(Succeed())
		}
	})

	// The one-replica rules above bound spec.replicas, which an external owner no longer decides, so External refuses the modes they protect.
	It("refuses an external replica owner with HoldCap or PrefixAffinity and accepts it otherwise", func() {
		o := holdCap("external-holdcap")
		o.Spec.ReplicasOwner = platformv1.ReplicasOwnerExternal
		refused(o, "replicasOwner External refuses admission.mode HoldCap")

		o = holdCap("external-affinity")
		o.Spec.Admission = nil
		o.Spec.ReplicasOwner = platformv1.ReplicasOwnerExternal
		o.Spec.Routing = &platformv1.InferenceRouting{Policy: platformv1.RoutingPolicyPrefixAffinity}
		refused(o, "replicasOwner External refuses routing.policy PrefixAffinity")

		o = holdCap("external-pending")
		o.Spec.Admission = nil
		o.Spec.ReplicasOwner = platformv1.ReplicasOwnerExternal
		o.Spec.Routing = &platformv1.InferenceRouting{Policy: platformv1.RoutingPolicyPendingPrefill}
		refused(o, "replicasOwner External refuses routing.policy PendingPrefill")

		o = holdCap("external-unknown")
		o.Spec.Admission = nil
		o.Spec.ReplicasOwner = "Autoscaler"
		refused(o, "spec.replicasOwner")

		for _, owner := range []string{platformv1.ReplicasOwnerController, platformv1.ReplicasOwnerExternal} {
			o := holdCap("owner-" + strings.ToLower(owner))
			o.Spec.Admission = nil
			o.Spec.ReplicasOwner = owner
			o.Spec.Routing = &platformv1.InferenceRouting{Policy: platformv1.RoutingPolicyLeastQueue}
			Expect(k8sClient.Create(ctx, o)).To(Succeed())
		}
		// HoldCap stays available to the controller as owner.
		o = holdCap("controller-holdcap")
		o.Spec.ReplicasOwner = platformv1.ReplicasOwnerController
		Expect(k8sClient.Create(ctx, o)).To(Succeed())
	})

	It("still accepts the committed legacy sample unchanged", func() {
		Expect(createSample("platform_v1_inferencedeployment.yaml", "legacy-sample")).To(Succeed())
	})

	// A sample the apiserver refuses is documentation that cannot be applied.
	It("accepts the committed HoldCap sample", func() {
		Expect(createSample("platform_v1_inferencedeployment_holdcap.yaml", "holdcap-sample")).To(Succeed())
	})

	// The digest lives in three places: the Go constant, the CEL literal and the hand-written manifest.
	// The specs above pin the first two together; this pins the manifest to them.
	It("pins the same digest the hand-written vLLM manifest runs", func() {
		raw, err := os.ReadFile(filepath.Join("..", "..", "config", "vllm", "deployment.yaml"))
		Expect(err).NotTo(HaveOccurred())
		m := regexp.MustCompile(`(?m)^\s*image:\s*(\S+)\s*$`).FindAllStringSubmatch(string(raw), -1)
		Expect(m).To(HaveLen(1))
		Expect(m[0][1]).To(Equal(platformv1.VLLMV0271Image))
	})
})
