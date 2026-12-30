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
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/gpufault"
)

// cardLines is one card's three fields as the exporter writes them.
func cardLines(uuid string, xid int) string {
	return fmt.Sprintf("DCGM_FI_DEV_XID_ERRORS{gpu=\"0\",UUID=%q} %d\n", uuid, xid) +
		fmt.Sprintf("DCGM_FI_DEV_ECC_DBE_VOL_TOTAL{gpu=\"0\",UUID=%q} 0\n", uuid) +
		fmt.Sprintf("DCGM_FI_DEV_ECC_SBE_VOL_TOTAL{gpu=\"0\",UUID=%q} 0\n", uuid)
}

// scrapeOf is a fresh observation of an exposition, assessed as the scraper assesses it.
func scrapeOf(t *testing.T, body string) GPUFaultObservation {
	t.Helper()
	readings, err := gpufault.ParseExposition([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	a, err := gpufault.Assess(readings)
	if err != nil {
		t.Fatal(err)
	}
	return GPUFaultObservation{Assessment: a, LastSuccess: gfT0, FaultSince: gfT0, ReadingSince: gfT0}
}

// latchSteps feeds one scrape after another through the decision, carrying the latch and the condition forward as
// the annotation and the status do, and returns each decision.
func latchSteps(t *testing.T, acknowledged string, scrapes ...string) []gpuFaultDecision {
	t.Helper()
	var out []gpuFaultDecision
	latch, prev := "", (*metav1.Condition)(nil)
	for _, body := range scrapes {
		d := decideGPUFault(scrapeOf(t, body), true, gfT0, time.Minute, latch, acknowledged, prev)
		out = append(out, d)
		latch, prev = d.latch, &d.healthy
	}
	return out
}

const (
	xidA = "GPU-A/DCGM_FI_DEV_XID_ERRORS=79"
	xidB = "GPU-B/DCGM_FI_DEV_XID_ERRORS=79"
	xidC = "GPU-C/DCGM_FI_DEV_XID_ERRORS=79"
)

// A latch is released only by a reading of the cards it names.
// A fault on another card joins the latch, so a card that left the scrape stays latched until it is read again.
// Mutation that must turn this red: replace the latch with the new reading's fingerprint.
func TestAFaultOnAnotherCardJoinsTheLatchOfACardNoLongerRead(t *testing.T) {
	d := latchSteps(t, "",
		cardLines("GPU-A", 79)+cardLines("GPU-B", 0), // A faults
		cardLines("GPU-B", 79),                       // A leaves the scrape and B faults
		cardLines("GPU-B", 0),                        // B reads clean and A is still not read
		cardLines("GPU-A", 0)+cardLines("GPU-B", 0),  // both are read, and both read zero
	)
	if d[0].latch != xidA || d[0].taint != +1 {
		t.Fatalf("step 1: latch %q taint %d", d[0].latch, d[0].taint)
	}
	if d[1].latch != xidA+","+xidB || !d[1].newLatch || d[1].taint != +1 {
		t.Fatalf("step 2: latch %q newLatch %v taint %d, want both cards latched", d[1].latch, d[1].newLatch, d[1].taint)
	}
	if d[1].healthy.Message != "fault "+xidA+","+xidB {
		t.Fatalf("step 2: message %q, want the whole latched state named", d[1].healthy.Message)
	}
	if d[2].latch != xidA+","+xidB || d[2].taint != +1 || d[2].healthy.Status != metav1.ConditionFalse {
		t.Fatalf("step 3: latch %q taint %d healthy %s/%s, want the node held for the card that was not read",
			d[2].latch, d[2].taint, d[2].healthy.Status, d[2].healthy.Reason)
	}
	if d[3].latch != "" || d[3].taint != -1 || d[3].healthy.Reason != gpuHealthyReasonNoFault {
		t.Fatalf("step 4: latch %q taint %d reason %s, want the latch released by a clean reading of every card it named",
			d[3].latch, d[3].taint, d[3].healthy.Reason)
	}
}

// A third card joins the same way, and a reading that repeats what is latched changes nothing.
func TestAThirdCardJoinsAndARepeatedReadingLeavesTheLatchAlone(t *testing.T) {
	d := latchSteps(t, "",
		cardLines("GPU-A", 79),
		cardLines("GPU-B", 79),
		cardLines("GPU-C", 79),
		cardLines("GPU-C", 79),
		cardLines("GPU-B", 0)+cardLines("GPU-C", 0),
	)
	all := xidA + "," + xidB + "," + xidC
	if d[2].latch != all || !d[2].newLatch {
		t.Fatalf("step 3: latch %q newLatch %v, want %q", d[2].latch, d[2].newLatch, all)
	}
	if d[3].latch != all || d[3].newLatch {
		t.Fatalf("step 4: latch %q newLatch %v, want the same latch and no new one", d[3].latch, d[3].newLatch)
	}
	if d[4].latch != all || d[4].taint != +1 {
		t.Fatalf("step 5: latch %q taint %d, want it held: GPU-A was not read", d[4].latch, d[4].taint)
	}
}

// A card the reading carries is described by the reading alone, as before: its new fault takes its old one's place.
func TestACardThatIsReadIsLatchedAsItReadsNow(t *testing.T) {
	d := latchSteps(t, "",
		cardLines("GPU-A", 79)+cardLines("GPU-B", 0),
		cardLines("GPU-A", 48)+cardLines("GPU-B", 0),
		cardLines("GPU-A", 0)+cardLines("GPU-B", 79),
	)
	if want := "GPU-A/DCGM_FI_DEV_XID_ERRORS=48"; d[1].latch != want {
		t.Fatalf("step 2: latch %q, want %q", d[1].latch, want)
	}
	if d[2].latch != xidB {
		t.Fatalf("step 3: latch %q, want %q: GPU-A was read and carries no fault", d[2].latch, xidB)
	}
}

// A card that is in the scrape without the field its fault was latched on has not been read on that field.
// Its latched part stays, as it does for a card that is not in the scrape at all.
// Mutation that must turn this red: carry a latched part only when its card is missing from the scrape.
func TestALatchedFieldThatIsNotReadStaysLatched(t *testing.T) {
	// GPU-A is still scraped, with its double-bit count and without its Xid field.
	withoutXid := "DCGM_FI_DEV_ECC_DBE_VOL_TOTAL{gpu=\"0\",UUID=\"GPU-A\"} 0\n"
	d := latchSteps(t, "",
		cardLines("GPU-A", 79)+cardLines("GPU-B", 0),
		withoutXid+cardLines("GPU-B", 79),
		cardLines("GPU-B", 0),
	)
	if d[1].latch != xidA+","+xidB {
		t.Fatalf("step 2: latch %q, want GPU-A's part kept beside GPU-B's", d[1].latch)
	}
	if d[2].latch != xidA+","+xidB || d[2].taint != +1 {
		t.Fatalf("step 3: latch %q taint %d, want the node held: GPU-A's Xid was never read again", d[2].latch, d[2].taint)
	}
}

// An acknowledgement releases the node only when it takes the whole held state.
// It is exact on the cards the reading carries, and a held card that is not read must be acknowledged by name.
// Mutation that must turn this red: compare the acknowledgement with the reading's fingerprint alone.
func TestAnAcknowledgementMustTakeEveryHeldCard(t *testing.T) {
	both := xidA + "," + xidB
	decide := func(body, latched, ack string) gpuFaultDecision {
		t.Helper()
		return decideGPUFault(scrapeOf(t, body), true, gfT0, time.Minute, latched, ack, nil)
	}
	released := func(d gpuFaultDecision) bool {
		return d.latch == "" && d.taint == -1 && d.healthy.Reason == gpuHealthyReasonAcknowledged
	}
	onlyB := cardLines("GPU-B", 79)

	// GPU-A is latched and not read, and GPU-B faults.
	if d := decide(onlyB, xidA, xidB); d.latch != both || d.taint != +1 || d.healthy.Status != metav1.ConditionFalse {
		t.Fatalf("acknowledging only the card that is read: latch %q taint %d healthy %s, want the node held for the other",
			d.latch, d.taint, d.healthy.Status)
	}
	if d := decide(onlyB, xidA, both); !released(d) {
		t.Fatalf("acknowledging both held cards: latch %q taint %d reason %s", d.latch, d.taint, d.healthy.Reason)
	}
	// The release is stable: the next reading still carries only GPU-B, and nothing is latched any more.
	if d := decide(onlyB, "", both); !released(d) {
		t.Fatalf("the reading after the release: latch %q taint %d reason %s", d.latch, d.taint, d.healthy.Reason)
	}
	// With every acknowledged card in the scrape the match is exact, as it always was.
	if d := decide(cardLines("GPU-A", 79), xidA, xidA); !released(d) {
		t.Fatalf("acknowledging a single fault: latch %q taint %d reason %s", d.latch, d.taint, d.healthy.Reason)
	}
	if d := decide(cardLines("GPU-A", 0)+onlyB, both, both); d.taint != +1 || d.latch != xidB {
		t.Fatalf("an acknowledged card that now reads clean: latch %q taint %d, want a fault: the reading is not the acknowledged one",
			d.latch, d.taint)
	}
	if d := decide(cardLines("GPU-A", 79)+cardLines("GPU-B", 48), both, both); d.taint != +1 {
		t.Fatalf("another Xid on an acknowledged card: taint %d, want a fault", d.taint)
	}
	if d := decide(onlyB, xidA, "not-a-part,"+both); d.taint != +1 {
		t.Fatalf("an acknowledgement with a part that names nothing: taint %d, want no match", d.taint)
	}
	// A part that is not card/field=value never stands for a card that was not read.
	for _, part := range []string{"bogus/", "bogus/field", "/field=1", "bogus/=1", "bogus/field=x"} {
		if d := decide(onlyB, "", part+","+xidB); d.taint != +1 {
			t.Fatalf("an acknowledgement with the part %q: taint %d, want no match", part, d.taint)
		}
	}
}

// latchPart is the form every part of a fingerprint has had since the latch was introduced: card, field and value.
var latchPart = regexp.MustCompile(`^[^,/=]+/[^,/=]+=[0-9]+$`)

// The latch stays a list of card/field=value parts, in card order, however many cards have come and gone.
// A controller of the release before this one reads that form, so an upgrade and a rollback both find a latch they
// can parse, and the annotation that carries it stays small.
// Mutation that must turn this red: carry every latched part forever.
func TestTheLatchKeepsItsFormAndItsSize(t *testing.T) {
	latch, prev := "", (*metav1.Condition)(nil)
	for i := range 200 {
		d := decideGPUFault(scrapeOf(t, cardLines(fmt.Sprintf("GPU-%08d-aaaa-bbbb-cccc-0123456789ab", i), 79)),
			true, gfT0, time.Minute, latch, "", prev)
		latch, prev = d.latch, &d.healthy
		if d.taint != +1 {
			t.Fatalf("card %d: taint %d", i, d.taint)
		}
	}
	parts := strings.Split(latch, ",")
	if len(parts) > maxCarriedFaults+1 {
		t.Fatalf("the latch has %d parts after 200 cards, want at most %d carried and the one read", len(parts), maxCarriedFaults)
	}
	if len(latch) > 2048 {
		t.Fatalf("the latch is %d bytes", len(latch))
	}
	for _, p := range parts {
		if !latchPart.MatchString(p) {
			t.Fatalf("part %q is not card/field=value", p)
		}
	}
	if !strings.Contains(latch, carriedOverflowPrefix) {
		t.Fatalf("latch %q does not say that parts were left out", latch)
	}
	// A latch that left parts out is not released by any reading, because the cards it no longer names were never read.
	clean := decideGPUFault(scrapeOf(t, cardLines("GPU-00000199-aaaa-bbbb-cccc-0123456789ab", 0)), true, gfT0, time.Minute, latch, "", prev)
	if clean.latch != latch || clean.taint != +1 {
		t.Fatalf("a clean reading of one card released a latch that names others: latch %q taint %d", clean.latch, clean.taint)
	}
	// The operator's acknowledgement of exactly that latch still releases it.
	acked := decideGPUFault(scrapeOf(t, cardLines("GPU-00000199-aaaa-bbbb-cccc-0123456789ab", 0)), true, gfT0, time.Minute, latch, latch, prev)
	if acked.latch != "" || acked.taint != -1 {
		t.Fatalf("an acknowledgement of the latch did not release it: latch %q taint %d", acked.latch, acked.taint)
	}
}

// An acknowledgement takes the faults it was given for and no fault that was left out of the latch since.
// Mutation that must turn this red: write the same overflow part whatever was left out.
func TestAnAcknowledgedOverflowDoesNotTakeALaterFault(t *testing.T) {
	card := func(i int) string { return fmt.Sprintf("GPU-%08d", i) }
	see := func(uuid, latch, acknowledged string) gpuFaultDecision {
		return decideGPUFault(scrapeOf(t, cardLines(uuid, 79)), true, gfT0, time.Minute, latch, acknowledged, nil)
	}
	latch := ""
	for i := range maxCarriedFaults + 2 {
		latch = see(card(i), latch, "").latch
	}
	acknowledged := latch
	if d := see(card(maxCarriedFaults+1), latch, acknowledged); d.taint != -1 {
		t.Fatalf("the latch %q was acknowledged and still held", latch)
	}
	// A card nobody has seen fails and leaves, and then the acknowledged ones fail again one at a time.
	latch = see("GPU-99999999", "", acknowledged).latch
	for round := range 3 {
		for i := range maxCarriedFaults + 2 {
			d := see(card(i), latch, acknowledged)
			if d.taint != +1 || d.latch == "" {
				t.Fatalf("round %d, card %d: the new card's fault was taken by an earlier acknowledgement: latch %q taint %d", round, i, d.latch, d.taint)
			}
			latch = d.latch
		}
	}
	// The same reading again changes nothing, so a held node is not written to in every reconcile.
	if again := see(card(maxCarriedFaults+1), latch, acknowledged); again.latch != latch {
		t.Fatalf("the latch changed without a new reading: %q, then %q", latch, again.latch)
	}
}
