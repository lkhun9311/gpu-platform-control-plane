package bench

import (
	"fmt"
	"sort"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("the study registry", func() {
	Describe("the price-of-protection sweep's arms", func() {
		It("names exactly the ten arms the pre-registration designs", func() {
			// Written out rather than regenerated from the same factors the code uses.
			//
			// A test that builds the expected names with the production function proves the function is
			// consistent with itself and nothing else.
			// These strings are what the runner passes on the command line and what a reader sees in
			// the report, so they are pinned literally: changing one has to be a deliberate edit here,
			// not a side effect of touching a format string.
			s, ok := LookupStudy(StudyPriceOfProtection)
			Expect(ok).To(BeTrue())
			Expect(s.Arms).To(Equal([]string{
				"R1",
				"default-fcfs",
				"mbt-0256-fcfs",
				"mbt-0256-priority",
				"mbt-0512-fcfs",
				"mbt-0512-priority",
				"mbt-1024-fcfs",
				"mbt-1024-priority",
				"mbt-2048-fcfs",
				"mbt-2048-priority",
			}))
		})

		It("orders the cells numerically when sorted as strings", func() {
			// The zero padding is the whole reason the names are not b256/b512/b1024.
			//
			// Without it a plain sort gives 1024, 2048, 256, 512 -- a table whose budget column counts
			// down and then up, which a reader corrects for silently and a script does not correct for
			// at all.
			var cells []string
			for _, budget := range priceOfProtectionBudgets {
				cells = append(cells, PriceOfProtectionArm(budget, "fcfs"))
			}
			sorted := append([]string(nil), cells...)
			sort.Strings(sorted)
			Expect(sorted).To(Equal(cells), "lexical order must be numeric order")
		})

		It("refuses to admit an arm from the other study", func() {
			pop, _ := LookupStudy(StudyPriceOfProtection)
			m5b, _ := LookupStudy(StudyM5BGateway)

			// The specific collision the study field exists to prevent.
			// The pre-registration's readings call this study's control "off", and M5-b has an arm by
			// that name which ran through a gateway.
			// Neither study may admit the other's condition.
			Expect(pop.Admits("off")).To(BeFalse())
			Expect(pop.Admits("kv-aware")).To(BeFalse())
			Expect(m5b.Admits("default-fcfs")).To(BeFalse())
			Expect(m5b.Admits("mbt-0512-priority")).To(BeFalse())

			// R1 is the one name both studies legitimately share: an isolated premium baseline means the
			// same thing in each, and both measure it as their ceiling.
			Expect(pop.Admits(ArmR1)).To(BeTrue())
			Expect(m5b.Admits(ArmR1)).To(BeTrue())
		})
	})

	Describe("evidence that predates the study field", func() {
		It("reads an empty study as the gateway experiment", func() {
			// Every raw file this repository has written so far carries no study at all.
			// They are M5-b's, because M5-b is the only experiment that has been run, and a report has to
			// keep reading them.
			s, ok := LookupStudy("")
			Expect(ok).To(BeTrue())
			Expect(s.ID).To(Equal(StudyM5BGateway))
		})

		It("does not invent a study for an identifier nobody registered", func() {
			_, ok := LookupStudy("price-of-protection")
			Expect(ok).To(BeFalse(), "a near-miss on a real study ID must not resolve")
		})
	})

	Describe("the repetition floor each registration fixed", func() {
		It("carries the number each pre-registration states, as a literal", func() {
			// Pinned literally for the reason the arm names above are: a table built from the production
			// values proves the registry is consistent with itself.
			// These numbers decide how many paid cells a study needs, so changing one has to be a deliberate
			// edit here.
			//
			// Zero means "this registration fixed no floor", which is a value and not an omission -- the same
			// distinction a nil Frozen draws.
			// A refusal reading zero declines to judge rather than treating it as a floor of none.
			for _, c := range []struct {
				id       string
				minReps  int
				interval bool
			}{
				{StudyM5BGateway, 5, true},
				{StudySharingMatrix, 5, true},
				{StudyTailCrossingShortLC, 2, false},
				{StudyTailCrossingMidLC, 2, false},
				{StudyTailCrossingLongLC, 2, false},
				{StudyPriceOfProtection, 0, false},
				{StudyThroughputLadder, 0, false},
				{StudyThroughputLadderDown, 0, false},
				{StudyThroughputLadderIndependent, 0, false},
				{StudyInstrumentValidation, 0, false},
				{StudyInstrumentValidationS2, 0, false},
			} {
				s, ok := LookupStudy(c.id)
				Expect(ok).To(BeTrue(), c.id)
				Expect(s.MinRepetitions).To(Equal(c.minReps), fmt.Sprintf("%s's repetition floor", c.id))
				Expect(s.PublishesInterval).To(Equal(c.interval), fmt.Sprintf("%s's interval promise", c.id))
			}
		})

		It("never promises an interval on fewer than three repetitions", func() {
			// The pair has to be read together, and this is the disagreement worth refusing.
			// Measured 2026-10-04 by calling the interval functions with two values: BootstrapCI returned
			// Lo=3998.000 Hi=4001.000 and PairedRatioCI returned Lo=22.8629 Hi=22.9770, both with an EMPTY
			// InvalidReason -- each declines only at n==1.
			// A two-point bootstrap has four distinct resamples, so those bounds ARE the two observations,
			// which this project's own report calls an OBSERVED RANGE rather than an interval.
			//
			// Three rather than five, because what is being excluded is the degenerate case the functions
			// cannot detect.
			// Whether five is required is a question for each registration, and the literal table above is
			// where that answer lives.
			for _, id := range KnownStudyIDs() {
				s, _ := LookupStudy(id)
				if !s.PublishesInterval || s.MinRepetitions == 0 {
					continue
				}
				Expect(s.MinRepetitions).To(BeNumerically(">=", 3),
					fmt.Sprintf("%s publishes an interval on %d repetitions, whose bounds would be the observations themselves", id, s.MinRepetitions))
			}
		})

		It("fixes a floor for every study that froze a load", func() {
			// A study with a frozen tuple is one a paid run can be bought for, and the cell count follows
			// from the floor.
			// Nothing else makes a new entry declare one: the registry's size is pinned nowhere, so an
			// eighth study added with both fields omitted would read as zero -- "no registration said" --
			// on a study whose registration certainly has to.
			//
			// Tied to Frozen rather than to a list of ids so that the next frozen study inherits the demand
			// instead of being added to a literal somebody has to remember to extend.
			for _, id := range KnownStudyIDs() {
				s, _ := LookupStudy(id)
				if s.Frozen == nil {
					continue
				}
				Expect(s.MinRepetitions).To(BeNumerically(">=", 1),
					fmt.Sprintf("%s freezes a load but fixes no repetition floor, so nothing says how many cells its question costs", id))
			}
		})
	})

	Describe("the report's arm column", func() {
		It("is wide enough for the longest arm any study defines", func() {
			// This was the literal 12, sized for M5-b's four names.
			// "mbt-0512-priority" is 17, so every column to its right would have been pushed out of
			// line in the one table a reader looks at -- and nothing would have failed.
			// Deriving the width means a new study cannot do that.
			widest := 0
			var widestName string
			for _, id := range KnownStudyIDs() {
				s, _ := LookupStudy(id)
				for _, a := range s.Arms {
					if len(a) > widest {
						widest, widestName = len(a), a
					}
				}
			}
			Expect(ArmColumnWidth).To(BeNumerically(">=", widest),
				fmt.Sprintf("arm %q does not fit", widestName))
		})

		It("keeps the columns aligned for the longest name", func() {
			// The property that matters is alignment, so it is checked by formatting rather than by
			// asserting a number equal to the one the production code computed.
			short := fmt.Sprintf("%-*s|", ArmColumnWidth, ArmR1)
			long := fmt.Sprintf("%-*s|", ArmColumnWidth, "mbt-0512-priority")
			Expect(short).To(HaveLen(len(long)))
		})
	})
})

// The GPU-hours-saved study sends the repeat's load through the same sender, so every registered field but its ID and
// its output count must be the repeat's.
// Mutation that turns this red: change any field of its entry, or count it by content frames.
var _ = Describe("the GPU-hours-saved study", func() {
	It("is registered like the hold-cap repeat but for its ID and the engine-token count", func() {
		repeat, ok := LookupStudy(StudyHoldCapProductRepeat)
		Expect(ok).To(BeTrue())
		saved, ok := LookupStudy(StudyGPUHoursSaved)
		Expect(ok).To(BeTrue())
		Expect(saved.ID).To(Equal("gpu-hours-saved-2026-12-12"))
		Expect(saved.OutputCountRule()).To(Equal(OutputCountEngineTokens))
		Expect(saved.SenderPoolSize).To(Equal(600))
		Expect(saved.RecordsReplayTiming).To(BeTrue())
		saved.ID, saved.OutputCount = repeat.ID, repeat.OutputCount
		Expect(saved).To(Equal(repeat))
	})
})

// The pooled-against-dedicated study replays the saved study's traces through the same sender, so only its ID and its
// two topology arms may differ; a load that drifted would make its cells incomparable with the saved study's.
// Mutation that turns this red: change any field of its entry, or name an admission mode as an arm.
var _ = Describe("the pooled-against-dedicated study", func() {
	It("is registered like the GPU-hours-saved study but for its ID and its topology arms", func() {
		saved, ok := LookupStudy(StudyGPUHoursSaved)
		Expect(ok).To(BeTrue())
		pooled, ok := LookupStudy(StudyPooledDedicated)
		Expect(ok).To(BeTrue())
		Expect(pooled.ID).To(Equal("pooled-vs-dedicated-2026-12-12"))
		Expect(pooled.Arms).To(Equal([]string{"Dedicated2", "Pooled2"}))
		Expect(pooled.OutputCountRule()).To(Equal(OutputCountEngineTokens))
		pooled.ID, pooled.Arms = saved.ID, saved.Arms
		Expect(pooled).To(Equal(saved))
	})
})

// The capacity study sends the GPU-hours-saved study's load, and that load compressed in time, through the same
// sender, so every registered field but its ID must be that study's.
// Mutation that turns this red: change any field of its entry.
var _ = Describe("the hold-cap capacity study", func() {
	It("is registered like the GPU-hours-saved study but for its ID", func() {
		saved, ok := LookupStudy(StudyGPUHoursSaved)
		Expect(ok).To(BeTrue())
		capacity, ok := LookupStudy(StudyHoldCapCapacity)
		Expect(ok).To(BeTrue())
		Expect(capacity.ID).To(Equal("holdcap-capacity-2026-12-12"))
		Expect(capacity.OutputCountRule()).To(Equal(OutputCountEngineTokens))
		Expect(capacity.SenderPoolSize).To(Equal(600))
		capacity.ID = saved.ID
		Expect(capacity).To(Equal(saved))
	})
})

// The reproduction study sends the capacity study's 1x load through the same sender, so every registered field but its
// ID must be that study's.
// Mutation that turns this red: change any field of its entry.
var _ = Describe("the hold-cap reproduction study", func() {
	It("is registered like the capacity study but for its ID", func() {
		capacity, ok := LookupStudy(StudyHoldCapCapacity)
		Expect(ok).To(BeTrue())
		reproduce, ok := LookupStudy(StudyHoldCapReproduce)
		Expect(ok).To(BeTrue())
		Expect(reproduce.ID).To(Equal("holdcap-reproduce-2026-12-13"))
		Expect(reproduce.OutputCountRule()).To(Equal(OutputCountEngineTokens))
		reproduce.ID = capacity.ID
		Expect(reproduce).To(Equal(capacity))
	})
})

// The later runs are new studies only so their rows cannot be pooled with the first run's; in every registered field
// they must be the same.
// Mutation that turns this red: change any field of a later run's entry.
var _ = Describe("the hold-cap product study's later runs", func() {
	for _, id := range []string{
		StudyHoldCapProductTransferR2, StudyHoldCapProductTransferBoundOff, StudyHoldCapProductRepeat,
		StudyHoldCapProductSplitR1, StudyHoldCapProductSplitR2, StudyHoldCapProductSplitR3, StudyHoldCapProductSplitR4,
	} {
		It(id+" is registered exactly like the first run but for its ID", func() {
			first, ok := LookupStudy(StudyHoldCapProductTransfer)
			Expect(ok).To(BeTrue())
			again, ok := LookupStudy(id)
			Expect(ok).To(BeTrue())
			Expect(again.ID).NotTo(Equal(first.ID))
			again.ID = first.ID
			// A study registered after the output-count contract must name it, and the repeat names the frame rule
			// every earlier run was scored under, which the first run leaves unset to mean the same thing.
			Expect(again.OutputCountRule()).To(Equal(OutputCountContentFrames))
			again.OutputCount = first.OutputCount
			Expect(again).To(Equal(first))
		})
	}
})
