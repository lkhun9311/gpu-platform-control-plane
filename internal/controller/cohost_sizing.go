package controller

import "fmt"

// The co-host profiles put two engines on one A10G, and the numbers here are why they fit.
// Every measured input is read from one engine's own startup report on that card, with this model and image:
// experiments/a10g-capacity/runs/s2/run/results/engine.log, lines 40-46 for the first (cold) start.
// The KV size of a token is the model's shape, and line 6711's 402,592 tokens in 13.82 GiB agree with it.
const (
	// a10gVisibleMiB is what the engine saw as the device's total: "Free memory on device (21.81/22.06 GiB)".
	a10gVisibleMiB = 22.06 * 1024
	// a10gPreUsedMiB was already in use before the engine started: 22.06 - 21.81 GiB.
	a10gPreUsedMiB = 0.25 * 1024
	// engineConsumedMiB is weights and non-torch memory, the engine's own CUDA context included: "5.99 GiB for consumed memory".
	engineConsumedMiB = 5.99 * 1024
	// enginePeakActivationMiB is the cold start's "0.58 GiB for peak activation"; a warm start reported 0.04, and the larger is used.
	enginePeakActivationMiB = 0.58 * 1024
	// engineCUDAGraphMiB is "0.22 GiB for CUDAGraph memory".
	engineCUDAGraphMiB = 0.22 * 1024
	// qwen25_3bKVBytesPerToken is 2 (K and V) x 36 layers x 2 KV heads x 128 dims x 2 bytes of fp16.
	qwen25_3bKVBytesPerToken = 2 * 36 * 2 * 128 * 2
	// cohostReserveMiB is left unclaimed on the card, the reserve the earlier shared-card sizing used for the driver.
	cohostReserveMiB = 1.0 * 1024
)

const (
	// cohostEngines is how many engines the profile is sized to share one card: a stable and its canary.
	cohostEngines = 2
	// cohostKVCacheBytes is each engine's absolute KV budget, 3 GiB, under the 3.6 GiB the card leaves each of two.
	cohostKVCacheBytes = 3 << 30
	// cohostMaxModelLen and cohostMaxNumSeqs bound the worst case: every admitted sequence at full context.
	cohostMaxModelLen = 4096
	cohostMaxNumSeqs  = 16
	// cohostUtilizationArg is the startup check only: vLLM refuses to start when free memory is below this share of the card.
	// 0.45 of 22.06 GiB is 9.93 GiB, an engine's own footprint of 9.79 GiB rounded up, and below the 12.02 GiB a second engine finds free.
	cohostUtilizationArg = "--gpu-memory-utilization=0.45"
	cohostUtilization    = 0.45
)

// cohostSizing is the arithmetic of the co-host profiles, kept as values so a test can refuse a change that stops fitting.
type cohostSizing struct {
	// EngineMiB is one engine's whole footprint: everything but the cache, plus the cache.
	EngineMiB float64
	// CardUsedMiB is what two engines and the memory used before them take of the card.
	CardUsedMiB float64
	// MaxKVMiBPerEngine is the largest cache each of two engines could have and still leave the reserve.
	MaxKVMiBPerEngine float64
	// KVTokensPerEngine is the tokens one engine's cache holds.
	KVTokensPerEngine int
	// WorstCaseTokens is every admitted sequence at full context.
	WorstCaseTokens int
	// FreeForSecondMiB is what an engine sees free when it starts beside the other, as in a canary start or a Recreate.
	FreeForSecondMiB float64
	// StartupAskMiB is what the utilization fraction makes vLLM require free at startup.
	StartupAskMiB float64
}

func cohostArithmetic(kvBytes int64, maxNumSeqs int) cohostSizing {
	nonKV := engineConsumedMiB + enginePeakActivationMiB + engineCUDAGraphMiB
	kvMiB := float64(kvBytes) / (1 << 20)
	engine := nonKV + kvMiB
	return cohostSizing{
		EngineMiB:         engine,
		CardUsedMiB:       a10gPreUsedMiB + cohostEngines*engine,
		MaxKVMiBPerEngine: (a10gVisibleMiB - a10gPreUsedMiB - cohostEngines*nonKV - cohostReserveMiB) / cohostEngines,
		KVTokensPerEngine: int(kvBytes / qwen25_3bKVBytesPerToken),
		WorstCaseTokens:   maxNumSeqs * cohostMaxModelLen,
		FreeForSecondMiB:  a10gVisibleMiB - a10gPreUsedMiB - engine,
		StartupAskMiB:     cohostUtilization * a10gVisibleMiB,
	}
}

// check says why a sizing does not fit, or returns nil.
func (s cohostSizing) check(kvBytes int64) error {
	kvMiB := float64(kvBytes) / (1 << 20)
	if kvMiB > s.MaxKVMiBPerEngine {
		return fmt.Errorf("a %.0f MiB cache exceeds the %.0f MiB each of two engines can have and keep the %.0f MiB reserve", kvMiB, s.MaxKVMiBPerEngine, float64(cohostReserveMiB))
	}
	if s.WorstCaseTokens > s.KVTokensPerEngine {
		return fmt.Errorf("every admitted sequence at full context is %d tokens, over the %d the cache holds, so the engine would preempt", s.WorstCaseTokens, s.KVTokensPerEngine)
	}
	if s.StartupAskMiB > s.FreeForSecondMiB {
		return fmt.Errorf("the startup check asks %.0f MiB free and an engine starting beside the other finds %.0f MiB", s.StartupAskMiB, s.FreeForSecondMiB)
	}
	if s.StartupAskMiB < s.EngineMiB {
		return fmt.Errorf("the startup check asks %.0f MiB, less than the engine's own %.0f MiB, so it would admit a start the card cannot hold", s.StartupAskMiB, s.EngineMiB)
	}
	return nil
}
