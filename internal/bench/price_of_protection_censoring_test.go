package bench

import (
	"strings"
	"testing"
)

// A censored tail is a lower bound, and reading 4 divides the control's tail by R1's.
// Either one censored, pooled or in a single repetition, leaves the readings with no answer.
// Mutation that turns it red: drop the censored() refusal from popReadingFour.
func TestACensoredControlOrBaselineGivesNoPoPAnswer(t *testing.T) {
	cell := []ArmSummary{popCell("mbt-0512-priority", 1.5, 1.1, 0.9, 0.98)}
	if res := EvaluatePriceOfProtection(popR1(), popControl(), cell, PremiumTenant, NoisyTenant); res.Answer == "" {
		t.Fatal("the uncensored fixture gives no answer, so the cases below would pass for the wrong reason")
	}
	for name, mark := range map[string]func(r1, control *ArmSummary){
		"control":                func(_, c *ArmSummary) { c.Censored = true },
		"R1":                     func(r, _ *ArmSummary) { r.Censored = true },
		"one control repetition": func(_, c *ArmSummary) { c.AnyRepetitionCensored = true },
		"one R1 repetition":      func(r, _ *ArmSummary) { r.AnyRepetitionCensored = true },
	} {
		r1, control := popR1(), popControl()
		mark(&r1, &control)
		res := EvaluatePriceOfProtection(r1, control, cell, PremiumTenant, NoisyTenant)
		if r4 := readingByID(res, "4"); res.Answer != "" || !r4.NotEvaluable || !strings.Contains(r4.Detail, "censored") {
			t.Fatalf("%s censored: answer %q, reading 4 %+v", name, res.Answer, r4)
		}
	}
}

// Pooling averages a censored repetition away, so the pooled flag alone lets the cell be scored.
// Mutation that turns it red: read c.Censored instead of censored(c) in scoreCells.
func TestACellWithACensoredRepetitionIsNotScored(t *testing.T) {
	cell := popCell("mbt-0512-priority", 1.5, 1.1, 0.9, 0.98)
	cell.AnyRepetitionCensored = true
	res := EvaluatePriceOfProtection(popR1(), popControl(), []ArmSummary{cell}, PremiumTenant, NoisyTenant)
	if r1 := readingByID(res, "1"); r1.Fired || !strings.Contains(r1.Detail, "censored tail") {
		t.Fatalf("reading 1 over a cell with a censored repetition: %+v", r1)
	}
}

// Reading 3 asks whether any cell beats the control, and a cell with no tail or a censored one has no p99 to beat it with.
// Mutation that turns it red: take the best improvement over every cell in popReadingThree.
func TestReadingThreeIgnoresCellsThatCannotBeScored(t *testing.T) {
	worse := popCell("mbt-0512-priority", 12.0, 5.0, 1.0, 1.0)
	starved := popCell("mbt-0256-fcfs", 1.0, 1.0, 1.0, 1.0)
	starved.TTFTMsP99, starved.TailSampleSize, starved.TPOTMsP99ByTenant = 0, 0, map[string]float64{}
	lowerBound := popCell("mbt-0256-fcfs", 1.0, 1.0, 1.0, 1.0)
	lowerBound.Censored = true
	thin := popCell("mbt-0256-fcfs", 1.0, 1.0, 1.0, 1.0)
	thin.TailSampleSize = MinTailSamples - 1
	for name, other := range map[string]ArmSummary{"a cell with no premium completion": starved} {
		res := EvaluatePriceOfProtection(popR1(), popControl(), []ArmSummary{worse, other}, PremiumTenant, NoisyTenant)
		r3 := readingByID(res, "3")
		if !r3.Fired || !strings.Contains(r3.Detail, "by 0.0 ms") || !strings.Contains(r3.Detail, other.Arm) {
			t.Fatalf("%s beside a cell worse than the control: reading 3 %+v", name, r3)
		}
	}
}

// A cell whose tail is not measured may still beat the control, so reading 3 does not say that no cell does.
// Mutation that turns it red: fire on the scored cells alone.
func TestReadingThreeDoesNotFireOverACellThatMayStillBeatTheControl(t *testing.T) {
	worse := popCell("mbt-0512-priority", 12.0, 5.0, 1.0, 1.0)
	lowerBound := popCell("mbt-0256-fcfs", 1.0, 1.0, 1.0, 1.0)
	lowerBound.Censored = true
	thin := popCell("mbt-0256-fcfs", 1.0, 1.0, 1.0, 1.0)
	thin.TailSampleSize = MinTailSamples - 1
	// One slow completion among few can lift the observed figure above the control.
	thinSlow := popCell("mbt-0256-fcfs", 12.0, 1.0, 1.0, 1.0)
	thinSlow.TailSampleSize = MinTailSamples - 1
	for name, other := range map[string]ArmSummary{"a censored cell": lowerBound, "a cell under the tail floor": thin,
		"a slow cell under the tail floor": thinSlow} {
		res := EvaluatePriceOfProtection(popR1(), popControl(), []ArmSummary{worse, other}, PremiumTenant, NoisyTenant)
		r3 := readingByID(res, "3")
		if r3.Fired || !r3.NotEvaluable || !strings.Contains(r3.Detail, other.Arm) {
			t.Errorf("%s: reading 3 %+v", name, r3)
		}
	}
}

// Reading 3 compares tails only, so a cell that lacks TPOT and has a whole tail still counts as beating the control.
func TestReadingThreeKeepsACellWithAWholeTailAndNoTPOT(t *testing.T) {
	worse := popCell("mbt-0512-priority", 12.0, 5.0, 1.0, 1.0)
	better := popCell("mbt-0256-fcfs", 1.0, 1.0, 1.0, 1.0)
	better.TPOTMsP99ByTenant = map[string]float64{}
	res := EvaluatePriceOfProtection(popR1(), popControl(), []ArmSummary{worse, better}, PremiumTenant, NoisyTenant)
	if r3 := readingByID(res, "3"); r3.Fired {
		t.Fatalf("a cell 900 ms under the control was left out of reading 3: %+v", r3)
	}
}
