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
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	kueuev1beta1 "sigs.k8s.io/kueue/apis/kueue/v1beta1"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/gpufault"
)

// gpuFaultTaintKey is the taint a DCGM-reported GPU fault puts on its node.
//
// It is a key of its own rather than the readiness taint, because the readiness path removes its taint
// whenever the kubelet is Ready, and a card can be faulted on a node whose kubelet is perfectly healthy.
const gpuFaultTaintKey = "platform.lkhun9311.github.io/gpu-fault"

// The annotations that carry the platform's own timestamps and the fault it has latched.
//
// They are annotations rather than status fields so that the API does not change for a study, and they hold
// RFC 3339 times with nanoseconds because a condition's lastTransitionTime is truncated to the second, which
// is coarser than the hops being measured.
const (
	gpuFaultAnnotationPrefix = "gpufault.platform.lkhun9311.github.io/"
	// annGPUFaultFingerprint is the latched fault; its presence, not the condition, is what survives a restart.
	annGPUFaultFingerprint = gpuFaultAnnotationPrefix + "fingerprint"
	// annGPUFaultObservedAt is when the first scrape carrying the latched fingerprint returned.
	annGPUFaultObservedAt = gpuFaultAnnotationPrefix + "observed-at"
	// annGPUFaultTaintedAt is written after the Node patch that added the taint succeeded.
	// A new fingerprint replacing a latched one does not move it, because the taint never came off.
	annGPUFaultTaintedAt = gpuFaultAnnotationPrefix + "tainted-at"
	// annGPUFaultClearedAt is when a fresh scrape without the fault, or an acknowledgement, released the latch.
	annGPUFaultClearedAt = gpuFaultAnnotationPrefix + "cleared-at"
	// annGPUFaultAcknowledged is written by an operator: a fingerprint here is not a fault any more.
	annGPUFaultAcknowledged = gpuFaultAnnotationPrefix + "acknowledged"
	// annGPUFaultReading is every value the last fresh scrape carried, written only when it changes.
	//
	// It is the evidence that a value the policy ignores was read and ignored rather than never read: a quiet
	// control proves nothing about an observer that had stopped observing.
	annGPUFaultReading = gpuFaultAnnotationPrefix + "reading"
	// annGPUFaultReadingAt is when the first scrape carrying that reading returned.
	annGPUFaultReadingAt = gpuFaultAnnotationPrefix + "reading-at"

	// annWorkloadDeactivatedAt is when this platform sent the patch deactivating a Workload.
	annWorkloadDeactivatedAt = gpuFaultAnnotationPrefix + "deactivated-at"
	// annWorkloadDeactivatedNode names the faulted node; only Workloads carrying it are ever reactivated.
	annWorkloadDeactivatedNode = gpuFaultAnnotationPrefix + "deactivated-node"
	// annWorkloadFingerprint is the fault that displaced the Workload.
	annWorkloadFingerprint = gpuFaultAnnotationPrefix + "deactivated-fingerprint"
	// annWorkloadReactivatedAt is when this platform sent the patch reactivating it.
	annWorkloadReactivatedAt = gpuFaultAnnotationPrefix + "reactivated-at"
)

// The two conditions the DCGM path adds to NodeHealth.
const (
	// conditionGPUSignal says whether the platform has a fresh reading of the node's cards at all.
	conditionGPUSignal = "GPUSignal"
	// conditionGPUHealthy says what that reading means; Unknown whenever it cannot say.
	conditionGPUHealthy = "GPUHealthy"

	gpuHealthyReasonNoFault        = "NoFault"
	gpuHealthyReasonAcknowledged   = "Acknowledged"
	gpuHealthyReasonSignalNotFresh = "SignalNotFresh"
	gpuHealthyReasonFieldMissing   = "FieldMissing"
	// gpuHealthyReasonLatched is used only when a fault is latched and the condition that named it is gone.
	gpuHealthyReasonLatched = "FaultLatched"
)

// faultSourceDCGM is the faultSignal source while a node is quarantined for a DCGM-reported fault.
const faultSourceDCGM = "dcgm"

// gpuResourceName is the extended resource whose Pods are displaced from a faulted node.
const gpuResourceName corev1.ResourceName = "nvidia.com/gpu"

// GPUFaultConfig turns on the DCGM fault path; a nil one on the reconciler leaves it exactly as it was.
type GPUFaultConfig struct {
	Store *GPUFaultStore
	// StaleAfter must be the source's, so that the reconciler and the scraper agree on what fresh means.
	StaleAfter time.Duration
	// EvictWorkloads lets the reconciler deactivate the Kueue Workloads of GPU Pods on a faulted node.
	EvictWorkloads bool
	// EvictServing lets the reconciler move Deployment-owned GPU Pods off a faulted node (nodehealth_gpufault_serving.go).
	EvictServing bool
	// ServingSurgeGrace is how long a surging engine may stay on the faulted node before it is evicted instead.
	ServingSurgeGrace time.Duration
	// APIReader lists a node's Pods without a cluster-wide Pod informer.
	APIReader client.Reader
	// Recorder may be nil, in which case no events are emitted.
	Recorder events.EventRecorder
	// Events is the scraper's wake-up channel; the controller watches it.
	Events chan event.GenericEvent
	// Now is the clock; nil means time.Now.
	Now func() time.Time

	// unwritten holds, by NodeHealth, each latch that was decided and whose write to the NodeHealth failed.
	mu        sync.Mutex
	unwritten map[types.UID]unwrittenLatch
}

// unwrittenLatch is a latch the node was tainted for and the NodeHealth does not carry yet.
type unwrittenLatch struct {
	latch      string
	observedAt time.Time
}

// remember keeps a latch whose write failed, so the next reconcile still judges its reading against it.
// The taint is on the node by then, and a reading that no longer showed the fault would otherwise be judged with no
// latch at all and take the taint off a card that was never read clean.
// It lasts as long as the operator process: a restart before the retry is not covered.
// It is kept by UID, so a NodeHealth made again under the same name, which may name another node, starts with none.
func (c *GPUFaultConfig) remember(nh *platformv1.NodeHealth, d gpuFaultDecision) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.unwritten == nil {
		c.unwritten = map[types.UID]unwrittenLatch{}
	}
	c.unwritten[nh.UID] = unwrittenLatch{latch: d.latch, observedAt: d.observedAt}
}

// forget drops what remember kept, once the NodeHealth carries the decision or is deleted.
func (c *GPUFaultConfig) forget(nh *platformv1.NodeHealth) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.unwritten, nh.UID)
}

func (c *GPUFaultConfig) remembered(nh *platformv1.NodeHealth) (unwrittenLatch, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	u, ok := c.unwritten[nh.UID]
	return u, ok
}

func (c *GPUFaultConfig) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *GPUFaultConfig) event(obj runtime.Object, eventtype, reason, action, note string, args ...any) {
	if c.Recorder != nil {
		c.Recorder.Eventf(obj, nil, eventtype, reason, action, note, args...)
	}
}

// gpuFaultDecision is what one observation means for one node.
type gpuFaultDecision struct {
	signal  metav1.Condition
	healthy metav1.Condition
	// latch is the fingerprint to hold after this reconcile, "" for none.
	latch string
	// newLatch is true when latch is a fingerprint that was not held before.
	newLatch bool
	// observedAt is when the scraper first saw latch; set only with newLatch.
	observedAt time.Time
	// taint is +1 to ensure the taint, -1 to remove it, 0 to leave it as it is.
	taint int
	// reading and readingAt are the fresh scrape's values and when they first appeared; empty when not fresh.
	reading   string
	readingAt time.Time
}

// decideGPUFault applies the rules the registration states, and nothing else:
// a fresh fault latches and taints, beside the latched faults of cards the reading does not carry; a fresh reading whose fault fields all read zero, or that carries exactly
// the acknowledged fault, or that carries no fault while the latched one is acknowledged, releases the latch;
// anything that is not fresh, or not complete, changes neither the latch nor the taint.
func decideGPUFault(obs GPUFaultObservation, hasObs bool, now time.Time, staleAfter time.Duration,
	latched, acknowledged string, prevHealthy *metav1.Condition) gpuFaultDecision {
	d := gpuFaultDecision{latch: latched}
	keepLatch := func(reason, msg string) {
		// While a fault is latched the card stays faulted, whatever the signal does; the reason and message are
		// the fault's, not the signal's, so that what an operator reads is what the taint is for.
		if latched != "" {
			r, m := gpuHealthyReasonLatched, "fault "+latched+" is latched"
			if prevHealthy != nil && prevHealthy.Status == metav1.ConditionFalse {
				r, m = prevHealthy.Reason, prevHealthy.Message
			}
			d.healthy = metav1.Condition{Type: conditionGPUHealthy, Status: metav1.ConditionFalse, Reason: r, Message: m}
			d.taint = +1
			return
		}
		d.healthy = metav1.Condition{Type: conditionGPUHealthy, Status: metav1.ConditionUnknown, Reason: reason, Message: msg}
	}

	fresh := hasObs && !obs.LastSuccess.IsZero() && now.Sub(obs.LastSuccess) <= staleAfter
	if !fresh {
		reason, msg := signalReasonNoObservation, "no scrape of this node's exporter has succeeded since the operator started"
		switch {
		case hasObs && obs.LastFailure.After(obs.LastSuccess) && obs.FailureReason != "":
			reason, msg = obs.FailureReason, obs.FailureDetail
		case hasObs && !obs.LastSuccess.IsZero():
			// The message names the bound, not the age: an age would change on every reconcile and turn each one
			// into a status write.
			reason, msg = signalReasonStale, fmt.Sprintf("no successful scrape for more than %s", staleAfter)
		}
		d.signal = metav1.Condition{Type: conditionGPUSignal, Status: metav1.ConditionFalse, Reason: reason, Message: msg}
		keepLatch(gpuHealthyReasonSignalNotFresh, "no fresh reading of this node's cards: "+reason)
		return d
	}
	d.signal = metav1.Condition{Type: conditionGPUSignal, Status: metav1.ConditionTrue, Reason: signalReasonFresh,
		Message: fmt.Sprintf("%d card(s) read within %s", obs.Assessment.Cards, staleAfter)}
	d.reading, d.readingAt = obs.Assessment.Reading(), obs.ReadingSince

	// fp is the reading's own faults, and held is those beside the latched faults of cards the reading did not carry.
	// The two are the same string unless a latched card is missing from the scrape.
	fp := obs.Assessment.Fingerprint()
	held := fp
	if fp != "" {
		held = heldFaults(latched, fp, obs.Assessment)
	}
	switch {
	case fp != "" && !acknowledges(acknowledged, held, fp, obs.Assessment):
		d.healthy = metav1.Condition{Type: conditionGPUHealthy, Status: metav1.ConditionFalse,
			Reason: obs.Assessment.Reason(), Message: "fault " + held}
		d.taint = +1
		if held != latched {
			d.latch, d.newLatch, d.observedAt = held, true, obs.FaultSince
		}
	case fp != "":
		// Exactly the acknowledged fault: the operator has taken it, and a different one would not match.
		// The whole held state must be acknowledged, so an acknowledgement of the card still read does not
		// release a card that is not (acknowledges).
		d.healthy = metav1.Condition{Type: conditionGPUHealthy, Status: metav1.ConditionTrue,
			Reason: gpuHealthyReasonAcknowledged, Message: "fault " + held + " is acknowledged"}
		d.latch, d.taint = "", -1
	case len(obs.Assessment.Missing) > 0:
		// No fault among the fields that were read, and a fault field not read: health cannot be judged.
		keepLatch(gpuHealthyReasonFieldMissing, fmt.Sprintf("no readable value for %v", obs.Assessment.Missing))
	case latched != "" && sameParts(latched, acknowledged):
		// No fault now, and the operator has taken the one that is latched.
		// The case above ran only while the reading still carried that fault, so an application Xid replacing
		// it left the acknowledgement with nothing to match, and the registration's "only an operator's
		// acknowledgement clears the node" did not hold (codex audit, 2026-10-28).
		d.healthy = metav1.Condition{Type: conditionGPUHealthy, Status: metav1.ConditionTrue,
			Reason: gpuHealthyReasonAcknowledged, Message: "fault " + latched + " is acknowledged"}
		d.latch, d.taint = "", -1
	case latched != "" && (!obs.Assessment.Pristine() || !obs.Assessment.Covers(latched)):
		// No fault now, and not zero either: an application Xid has replaced the fatal one in the last-Xid field.
		// That is not a repair, so the latch holds until the fields read zero or the fault is acknowledged.
		// Nor is a scrape that no longer carries the faulted card: its absence says nothing about its recovery.
		keepLatch("", "")
	default:
		d.healthy = metav1.Condition{Type: conditionGPUHealthy, Status: metav1.ConditionTrue,
			Reason: gpuHealthyReasonNoFault, Message: "no fault field set on any card"}
		d.latch, d.taint = "", -1
	}
	return d
}

// maxCarriedFaults bounds the latched parts kept for cards a reading does not carry, so the annotation that holds
// the latch stays small whatever the exporter reports over the life of a node.
// Sixteen is two fault fields on each of eight cards, the most a node in this platform's pools has.
const maxCarriedFaults = 16

// carriedOverflowPrefix begins the part that stands in the latch for the parts left out past that bound.
// It has the form of every other part and names a card no scrape carries, so no reading covers it.
// The latch then holds until an operator acknowledges it, which is the safe side of having lost count.
//
// Its number is a digest of what was left out, so that leaving out one more part makes another latch.
// An acknowledgement of the latch before it then does not take a fault that nobody saw.
const carriedOverflowPrefix = "cards-not-listed/latched="

// overflowPart is the overflow part once dropped has been left out too; before is the part that stood there, or "".
func overflowPart(before string, dropped []string) string {
	sum := sha256.Sum256([]byte(before + "\n" + strings.Join(dropped, ",")))
	return carriedOverflowPrefix + strconv.FormatUint(binary.BigEndian.Uint64(sum[:]), 10)
}

// heldFaults is the fault state a node is held for: the reading's faults, and the latched faults of cards the
// reading does not carry.
//
// A latch is released only by a reading of the cards it names (Assessment.Covers).
// So a fault on one card says nothing about a latched card that has left the scrape, and that card's parts stay.
// So does a part whose card is in the scrape without that part's field (notRead).
// A card and field the reading does carry are described by the reading alone, as before parts were carried over.
//
// The result has the fingerprint's own form, card/field=value parts in card order, so the annotation reads the same
// to an operator and to a controller of an earlier release.
func heldFaults(latched, fp string, a gpufault.Assessment) string {
	if latched == "" || latched == fp {
		return fp
	}
	// The same faults in another order are the same state, and writing them again would latch a fault that is not new.
	if sameParts(latched, fp) {
		return latched
	}
	var carried []string
	overflow := ""
	for part := range strings.SplitSeq(latched, ",") {
		switch {
		case part == "" || !notRead(part, a):
		case strings.HasPrefix(part, carriedOverflowPrefix):
			overflow = part
		default:
			carried = append(carried, part)
		}
	}
	if len(carried) > maxCarriedFaults-1 && (overflow != "" || len(carried) > maxCarriedFaults) {
		overflow = overflowPart(overflow, carried[maxCarriedFaults-1:])
		carried = carried[:maxCarriedFaults-1]
	}
	if overflow != "" {
		carried = append(carried, overflow)
	}
	if len(carried) == 0 {
		return fp
	}
	parts := append(carried, strings.Split(fp, ",")...)
	if sameParts(strings.Join(parts, ","), latched) {
		return latched
	}
	card := func(part string) string { uuid, _, _ := strings.Cut(part, "/"); return uuid }
	slices.SortStableFunc(parts, func(x, y string) int { return strings.Compare(card(x), card(y)) })
	return strings.Join(parts, ",")
}

// sameParts reports whether two fingerprints hold the same parts, in any order.
func sameParts(a, b string) bool {
	return slices.Equal(slices.Sorted(strings.SplitSeq(a, ",")), slices.Sorted(strings.SplitSeq(b, ",")))
}

// acknowledges reports whether an operator's acknowledgement takes the held fault state.
//
// The rule is the registration's: the reading must carry exactly the acknowledged fault.
// It is judged on the cards the reading carries, because a card missing from a scrape shows neither that fault nor
// another one.
// So the acknowledged parts of the cards that were read must be the reading's fingerprint, and every part held for
// a card that was not read must be acknowledged by name.
// A held or acknowledged part whose card is in the scrape without that part's field is not judged at all: the next
// whole reading decides, as it does when the reading carries no fault.
// The acknowledged parts count after the latch is released too, when nothing is held and they alone name the fault.
// The order of the parts says nothing, because a part carried over from an earlier reading can stand before the others.
func acknowledges(acknowledged, held, fp string, a gpufault.Assessment) bool {
	if acknowledged == "" {
		return false
	}
	for part := range strings.SplitSeq(held+","+acknowledged, ",") {
		if cardField, _, _ := strings.Cut(part, "="); slices.Contains(a.Missing, cardField) {
			return false
		}
	}
	if acknowledged == held {
		return true
	}
	taken := strings.Split(acknowledged, ",")
	// A part that is not card/field=value is kept in the comparison, so it can only make the match fail.
	read := slices.DeleteFunc(slices.Clone(taken), func(part string) bool {
		return isFaultPart(part) && notRead(part, a)
	})
	if !sameParts(strings.Join(read, ","), fp) {
		return false
	}
	for part := range strings.SplitSeq(held, ",") {
		if notRead(part, a) && !slices.Contains(taken, part) {
			return false
		}
	}
	return true
}

// notRead reports whether a reading says nothing about a part of a fingerprint.
// That is so when the part's card is not in the scrape, and when the card is there without a readable value for the
// part's field.
func notRead(part string, a gpufault.Assessment) bool {
	cardField, _, _ := strings.Cut(part, "=")
	return !a.Covers(part) || slices.Contains(a.Missing, cardField)
}

// isFaultPart reports whether a part of a fingerprint has its whole form: a card, a field and a whole number.
func isFaultPart(part string) bool {
	card, rest, ok := strings.Cut(part, "/")
	field, value, hasValue := strings.Cut(rest, "=")
	if !ok || !hasValue || card == "" || field == "" || value == "" {
		return false
	}
	return strings.Trim(value, "0123456789") == ""
}

// decideGPUFaultFor reads the inputs of decideGPUFault off the NodeHealth and the store.
func (r *NodeHealthReconciler) decideGPUFaultFor(nh *platformv1.NodeHealth) gpuFaultDecision {
	obs, ok := r.GPUFault.Store.Get(nh.Spec.NodeName)
	latched := nh.Annotations[annGPUFaultFingerprint]
	// A latch whose write failed is the latch all the same: the node was tainted for it.
	// It stands in for whatever the NodeHealth carries, an earlier and shorter latch included, because it was
	// decided after that one and from it.
	pending, unwritten := r.GPUFault.remembered(nh)
	unwritten = unwritten && latched != pending.latch
	if unwritten {
		latched = pending.latch
	}
	prev := meta.FindStatusCondition(nh.Status.Conditions, conditionGPUHealthy)
	if unwritten {
		// The condition on the NodeHealth describes the latch that was written, and a held latch would repeat it.
		prev = nil
	}
	d := decideGPUFault(obs, ok, r.GPUFault.now(), r.GPUFault.StaleAfter,
		latched, nh.Annotations[annGPUFaultAcknowledged], prev)
	if unwritten && d.latch == latched && !d.newLatch {
		// Still held and still not on the NodeHealth, so it is written now, with the time it was first read.
		d.newLatch, d.observedAt = true, pending.observedAt
	}
	return d
}

// applyGPUFaultToNode changes the node's taints as decided and reports whether they changed.
func applyGPUFaultToNode(node *corev1.Node, d gpuFaultDecision) bool {
	switch d.taint {
	case +1:
		return ensureGPUFaultTaint(node)
	case -1:
		return removeGPUFaultTaint(node)
	}
	return false
}

func isGPUFaultTaint(t corev1.Taint) bool {
	return t.Key == gpuFaultTaintKey && t.Effect == corev1.TaintEffectNoSchedule
}

func ensureGPUFaultTaint(node *corev1.Node) bool {
	if slices.ContainsFunc(node.Spec.Taints, isGPUFaultTaint) {
		return false
	}
	node.Spec.Taints = append(node.Spec.Taints, corev1.Taint{
		Key: gpuFaultTaintKey, Value: "true", Effect: corev1.TaintEffectNoSchedule,
	})
	return true
}

func removeGPUFaultTaint(node *corev1.Node) bool {
	before := len(node.Spec.Taints)
	node.Spec.Taints = slices.DeleteFunc(node.Spec.Taints, isGPUFaultTaint)
	return len(node.Spec.Taints) != before
}

// applyGPUFaultToStatus writes the two conditions; the phase a latched fault means is set by the caller.
func applyGPUFaultToStatus(status *platformv1.NodeHealthStatus, d gpuFaultDecision, generation int64) {
	d.signal.ObservedGeneration = generation
	d.healthy.ObservedGeneration = generation
	meta.SetStatusCondition(&status.Conditions, d.signal)
	meta.SetStatusCondition(&status.Conditions, d.healthy)
}

// displacedPodPoll is how often a NodeHealth looks again while a displaced Workload waits for its old Pods to leave the
// faulted node: nothing it watches announces a Pod's departure.
const displacedPodPoll = 2 * time.Second

// recordGPUFault writes the platform's timestamps, displaces GPU work from a faulted node and brings back what
// it displaced.
// It runs after the Node patch, so that tainted-at is a time the taint existed.
// It returns how soon to look again: displacedPodPoll while a displaced Workload waits for its Pods to leave the
// node, otherwise zero.
func (r *NodeHealthReconciler) recordGPUFault(ctx context.Context, nh *platformv1.NodeHealth, d gpuFaultDecision,
	node *corev1.Node) (time.Duration, error) {
	cfg := r.GPUFault
	base := nh.DeepCopy()
	if nh.Annotations == nil {
		nh.Annotations = map[string]string{}
	}
	prevLatch := nh.Annotations[annGPUFaultFingerprint]
	stamp := func(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }
	switch {
	case d.newLatch:
		nh.Annotations[annGPUFaultFingerprint] = d.latch
		nh.Annotations[annGPUFaultObservedAt] = stamp(d.observedAt)
		// A fingerprint replacing a latched one keeps the taint on throughout, so tainted-at stays the start of that taint (issue #825).
		// Clearing it here would restamp it below and record an observe-to-taint sample for a taint nobody applied.
		if prevLatch == "" {
			delete(nh.Annotations, annGPUFaultTaintedAt)
			delete(nh.Annotations, annServingDisplacedAt)
		}
		delete(nh.Annotations, annGPUFaultClearedAt)
		gpuFaultTransitionsTotal.WithLabelValues(d.healthy.Reason).Inc()
		cfg.event(nh, corev1.EventTypeWarning, "GPUFaultObserved", "Observe", "node %s: %s", nh.Spec.NodeName, d.latch)
	case prevLatch != "" && d.latch == "":
		delete(nh.Annotations, annGPUFaultFingerprint)
		delete(nh.Annotations, annServingDisplacedAt)
		nh.Annotations[annGPUFaultClearedAt] = stamp(cfg.now())
		gpuFaultTransitionsTotal.WithLabelValues("Cleared").Inc()
		cfg.event(nh, corev1.EventTypeNormal, "GPUFaultCleared", "Clear", "node %s: %s (%s)", nh.Spec.NodeName,
			prevLatch, d.healthy.Reason)
	}
	if d.reading != "" && nh.Annotations[annGPUFaultReading] != d.reading {
		nh.Annotations[annGPUFaultReading] = d.reading
		nh.Annotations[annGPUFaultReadingAt] = stamp(d.readingAt)
	}
	if d.latch != "" && nh.Annotations[annGPUFaultTaintedAt] == "" && slices.ContainsFunc(node.Spec.Taints, isGPUFaultTaint) {
		at := cfg.now()
		nh.Annotations[annGPUFaultTaintedAt] = stamp(at)
		if obs, err := time.Parse(time.RFC3339Nano, nh.Annotations[annGPUFaultObservedAt]); err == nil {
			gpuFaultObserveToTaintSeconds.Observe(at.Sub(obs).Seconds())
		}
	}
	if !equalStringMaps(base.Annotations, nh.Annotations) {
		if err := r.Patch(ctx, nh, client.MergeFrom(base)); err != nil {
			return 0, fmt.Errorf("record gpu fault on nodehealth %s: %w", nh.Name, err)
		}
	}
	var workErr error
	if cfg.EvictWorkloads && d.latch != "" {
		// Kept, not returned: a training job that cannot be stopped must not keep the engines on the faulted card.
		workErr = r.displaceGPUWork(ctx, nh, d.latch)
	}
	servingWaiting := false
	// Only once the taint exists, so the replacement engine cannot be scheduled back onto the faulted card.
	if cfg.EvictServing && d.latch != "" && nh.Annotations[annGPUFaultTaintedAt] != "" {
		var err error
		if servingWaiting, err = r.displaceServing(ctx, nh, d.latch); err != nil {
			return 0, errors.Join(workErr, err)
		}
	}
	if workErr != nil {
		return 0, workErr
	}
	waiting, err := r.reactivateDisplaced(ctx, nh)
	if err != nil || !waiting && !servingWaiting {
		return 0, err
	}
	return displacedPodPoll, nil
}

func equalStringMaps(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}
	return true
}

// ownerKindJob is the controller kind of a Pod whose Kueue Workload the fault path can displace and requeue.
const ownerKindJob = "Job"

// displaceGPUWork deactivates the Kueue Workload of every GPU Pod still on the faulted node.
//
// Deactivation is Kueue's own eviction: it suspends the Job, which stops its Pods and releases the quota, and
// reactivating the Workload requeues it.
// Deleting the Pods instead would have the Job recreate them inside the same admission, so Kueue would never
// learn that the placement failed.
// A GPU Pod with no Workload is reported and left alone: nothing here may stop work Kueue did not admit.
func (r *NodeHealthReconciler) displaceGPUWork(ctx context.Context, nh *platformv1.NodeHealth, fp string) error {
	cfg := r.GPUFault
	log := logf.FromContext(ctx)
	var pods corev1.PodList
	if err := cfg.APIReader.List(ctx, &pods, client.MatchingFields{"spec.nodeName": nh.Spec.NodeName}); err != nil {
		return fmt.Errorf("list pods on faulted node %s: %w", nh.Spec.NodeName, err)
	}
	// An error on one Pod is kept and the others are still displaced, as displaceServing does.
	var failed error
	for i := range pods.Items {
		p := &pods.Items[i]
		if p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed || !requestsGPU(p) {
			continue
		}
		owner := metav1.GetControllerOf(p)
		if owner == nil || owner.Kind != ownerKindJob {
			// With serving eviction on, a Deployment's Pod is displaceServing's, and reporting it here would say it was left.
			if cfg.EvictServing && owner != nil && owner.Kind == ownerKindReplicaSet {
				continue
			}
			cfg.event(nh, corev1.EventTypeWarning, "GPUFaultPodNotDisplaced", "Displace",
				"pod %s/%s uses a GPU on the faulted node and has no Job owner, so no Kueue Workload to evict", p.Namespace, p.Name)
			continue
		}
		var wls kueuev1beta1.WorkloadList
		if err := r.List(ctx, &wls, client.InNamespace(p.Namespace), client.MatchingLabels{kueueJobUIDLabel: string(owner.UID)}); err != nil {
			failed = errors.Join(failed, fmt.Errorf("list workloads for pod %s/%s: %w", p.Namespace, p.Name, err))
			continue
		}
		if len(wls.Items) == 0 {
			cfg.event(nh, corev1.EventTypeWarning, "GPUFaultPodNotDisplaced", "Displace",
				"pod %s/%s uses a GPU on the faulted node and its Job has no Kueue Workload", p.Namespace, p.Name)
			continue
		}
		handoff, err := r.restartLifecycleOwns(ctx, p.Namespace, owner)
		if err != nil {
			failed = errors.Join(failed, fmt.Errorf("find the training job of pod %s/%s: %w", p.Namespace, p.Name, err))
			continue
		}
		for j := range wls.Items {
			wl := &wls.Items[j]
			if !ptr.Deref(wl.Spec.Active, true) {
				continue
			}
			base := wl.DeepCopy()
			wl.Spec.Active = new(false)
			if wl.Annotations == nil {
				wl.Annotations = map[string]string{}
			}
			at := cfg.now()
			wl.Annotations[annWorkloadDeactivatedAt] = at.UTC().Format(time.RFC3339Nano)
			wl.Annotations[annWorkloadDeactivatedNode] = nh.Spec.NodeName
			wl.Annotations[annWorkloadFingerprint] = fp
			delete(wl.Annotations, annWorkloadReactivatedAt)
			// In the same patch as the deactivation, so there is no moment the Workload is deactivated by this path and
			// not yet marked as handed over, in which reactivateDisplaced could requeue it.
			if handoff {
				wl.Annotations[AnnRestartHandoff] = fp
			}
			// Conditioned on the version the active check above read: an operator who deactivated the Workload since then
			// stopped the job, and an unconditioned patch would add the handoff and have the restart lifecycle start it again.
			// On a conflict the pass reports it and the next one reads the Workload anew.
			if err := r.Patch(ctx, wl, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
				failed = errors.Join(failed, fmt.Errorf("deactivate workload %s/%s: %w", wl.Namespace, wl.Name, err))
				continue
			}
			gpuFaultWorkloadActionsTotal.WithLabelValues("deactivated").Inc()
			log.Info("Deactivated Workload on a faulted node", "workload", wl.Namespace+"/"+wl.Name, "node", nh.Spec.NodeName)
			cfg.event(wl, corev1.EventTypeWarning, "GPUFaultDeactivated", "Displace",
				"its pod %s ran on node %s, which carries GPU fault %s", p.Name, nh.Spec.NodeName, fp)
		}
	}
	return failed
}

// restartLifecycleOwns reports whether a Pod's Job belongs to a distributed MLTrainingJob that restarts.
//
// Read uncached, like the Pod list above.
// A Job or MLTrainingJob that cannot be found is not a restartable one: the fault path then does what it always
// did, which is the safe direction, because requeueing is what it did before.
func (r *NodeHealthReconciler) restartLifecycleOwns(ctx context.Context, ns string, jobRef *metav1.OwnerReference) (bool, error) {
	var job batchv1.Job
	if err := r.GPUFault.APIReader.Get(ctx, types.NamespacedName{Namespace: ns, Name: jobRef.Name}, &job); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	if job.UID != jobRef.UID {
		return false, nil
	}
	owner := metav1.GetControllerOf(&job)
	if owner == nil || owner.Kind != "MLTrainingJob" || owner.APIVersion != platformv1.GroupVersion.String() {
		return false, nil
	}
	var mltj platformv1.MLTrainingJob
	if err := r.GPUFault.APIReader.Get(ctx, types.NamespacedName{Namespace: ns, Name: owner.Name}, &mltj); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	return mltj.UID == owner.UID && restartable(&mltj), nil
}

// requestsGPU reports whether any container asks for a GPU, by request or by limit.
func requestsGPU(p *corev1.Pod) bool {
	for _, cs := range [][]corev1.Container{p.Spec.InitContainers, p.Spec.Containers} {
		for _, c := range cs {
			if q, ok := c.Resources.Requests[gpuResourceName]; ok && !q.IsZero() {
				return true
			}
			if q, ok := c.Resources.Limits[gpuResourceName]; ok && !q.IsZero() {
				return true
			}
		}
	}
	return false
}

// displacedStillInactive reports whether a Workload this NodeHealth displaced is still inactive and not handed to the
// restart lifecycle, read through the API reader so a deactivation the cache has not seen yet still counts.
// A NodeHealth being deleted keeps its finalizer while one is, because no other object will requeue it.
// A finished Workload has nothing left to requeue, so it does not hold the finalizer.
func (r *NodeHealthReconciler) displacedStillInactive(ctx context.Context, nh *platformv1.NodeHealth) (bool, error) {
	// An empty node name would match every Workload without the annotation, so it displaced nothing.
	if nh.Spec.NodeName == "" {
		return false, nil
	}
	var wls kueuev1beta1.WorkloadList
	if err := r.GPUFault.APIReader.List(ctx, &wls); err != nil {
		return false, fmt.Errorf("list workloads displaced from %s: %w", nh.Spec.NodeName, err)
	}
	for i := range wls.Items {
		wl := &wls.Items[i]
		if wl.Annotations[annWorkloadDeactivatedNode] == nh.Spec.NodeName && wl.Annotations[annWorkloadReactivatedAt] == "" &&
			wl.Annotations[AnnRestartHandoff] == "" && !ptr.Deref(wl.Spec.Active, true) &&
			!meta.IsStatusConditionTrue(wl.Status.Conditions, kueuev1beta1.WorkloadFinished) {
			return true, nil
		}
	}
	return false, nil
}

// reactivateDisplaced reactivates each Workload this platform deactivated for this node, once Kueue has
// finished evicting it.
//
// Waiting for Evicted and for the quota to be gone is what makes the requeue a new admission: reactivating
// while the old one is still being torn down would race Kueue's own eviction.
// Only Workloads carrying deactivated-node are touched, so a Workload a person deactivated stays deactivated.
//
// It also waits for the Job's Pods to leave the faulted node: Kueue releases the quota before the old Pod finishes
// terminating, and a Workload reactivated then is admitted while that Pod still holds the faulted card, after which
// the next pass finds the Pod on the faulted node and deactivates the Workload again (the 2026-11-07 drill counted
// about 18 such rounds).
// Waiting here rather than skipping terminating Pods in displaceGPUWork is what also keeps the quota from being
// handed out while the device is still held.
func (r *NodeHealthReconciler) reactivateDisplaced(ctx context.Context, nh *platformv1.NodeHealth) (bool, error) {
	// An empty node name would match every Workload without the annotation, so it displaced nothing.
	if nh.Spec.NodeName == "" {
		return false, nil
	}
	cfg := r.GPUFault
	var wls kueuev1beta1.WorkloadList
	if err := r.List(ctx, &wls); err != nil {
		return false, fmt.Errorf("list workloads to reactivate: %w", err)
	}
	// The Job UIDs that still have a Pod running or terminating on the faulted node, read past the cache.
	// A Pod its kubelet reported Succeeded or Failed holds no device, and a Job may keep such Pods for good.
	var onNode corev1.PodList
	if err := cfg.APIReader.List(ctx, &onNode, client.MatchingFields{"spec.nodeName": nh.Spec.NodeName}); err != nil {
		return false, fmt.Errorf("list pods on faulted node %s: %w", nh.Spec.NodeName, err)
	}
	stillThere := map[string]bool{}
	waiting := false
	for i := range onNode.Items {
		p := &onNode.Items[i]
		if p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
			continue
		}
		if owner := metav1.GetControllerOf(p); owner != nil && owner.Kind == ownerKindJob {
			stillThere[string(owner.UID)] = true
		}
	}
	for i := range wls.Items {
		wl := &wls.Items[i]
		// A Workload handed to the restart lifecycle is that lifecycle's: its attempt is retired and a new one admitted.
		// A finished one has nothing left to run, and Kueue would not admit it again.
		if wl.Annotations[annWorkloadDeactivatedNode] != nh.Spec.NodeName || wl.Annotations[annWorkloadReactivatedAt] != "" ||
			wl.Annotations[AnnRestartHandoff] != "" ||
			ptr.Deref(wl.Spec.Active, true) ||
			meta.IsStatusConditionTrue(wl.Status.Conditions, kueuev1beta1.WorkloadFinished) ||
			!meta.IsStatusConditionTrue(wl.Status.Conditions, kueuev1beta1.WorkloadEvicted) ||
			meta.IsStatusConditionTrue(wl.Status.Conditions, kueuev1beta1.WorkloadQuotaReserved) {
			continue
		}
		if stillThere[wl.Labels[kueueJobUIDLabel]] {
			waiting = true
			continue
		}
		base := wl.DeepCopy()
		wl.Spec.Active = new(true)
		wl.Annotations[annWorkloadReactivatedAt] = cfg.now().UTC().Format(time.RFC3339Nano)
		// Optimistic, so a Workload changed since this pass read it (by Kueue, or handed over) is reread, not overwritten.
		if err := r.Patch(ctx, wl, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
			return false, fmt.Errorf("reactivate workload %s/%s: %w", wl.Namespace, wl.Name, err)
		}
		gpuFaultWorkloadActionsTotal.WithLabelValues("reactivated").Inc()
		cfg.event(wl, corev1.EventTypeNormal, "GPUFaultReactivated", "Requeue",
			"evicted from faulted node %s; requeued so Kueue can admit it again", nh.Spec.NodeName)
	}
	return waiting, nil
}

// mapWorkloadToNodeHealth wakes the NodeHealth of the node a displaced Workload was taken from, so that its
// eviction finishing is what triggers the reactivation.
func (r *NodeHealthReconciler) mapWorkloadToNodeHealth(ctx context.Context, obj client.Object) []reconcile.Request {
	node := obj.GetAnnotations()[annWorkloadDeactivatedNode]
	if node == "" {
		return nil
	}
	return r.mapNodeToNodeHealth(ctx, &metav1.PartialObjectMetadata{Name: node})
}
