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

package gpumeter

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
)

// GPUNanos is GPU-time in GPU-nanoseconds, kept integral so that sums over periods add up exactly.
type GPUNanos int64

// String prints the value in GPU-seconds without rounding.
func (n GPUNanos) String() string {
	whole, frac := int64(n)/int64(time.Second), int64(n)%int64(time.Second)
	if frac == 0 {
		return strconv.FormatInt(whole, 10)
	}
	return strconv.FormatInt(whole, 10) + "." + strings.TrimRight(fmt.Sprintf("%09d", frac), "0")
}

// Usage is one tenant's GPU time in one period, kept apart by how it was observed.
type Usage struct {
	Attribution
	// Exact is the GPU time inside the period of the observed intervals whose first start is known.
	Exact    GPUNanos
	Observed int
	// StartIncomplete is the observed intervals whose first start was lost before the meter first saw the pod.
	// Their time runs from the earliest start still shown, so it undercounts by the lost runs.
	StartIncomplete      GPUNanos
	StartIncompleteCount int
	// Provisional is the open intervals' GPU time, each clipped at the period's end or now, whichever is earlier.
	Provisional GPUNanos
	Open        int
	// EstimateListTime is the time of the unobserved_end and end_unknown intervals, from their start to the last list
	// that saw them running.
	// A list says the pod object existed, not that its containers ran, so this can overstate as well as understate.
	EstimateListTime GPUNanos
	UnobservedEnd    int
	EndUnknown       int
	// PolicyChanged counts the intervals whose namespace resolved to another tenant, or to none, after they were
	// first recorded; their time stays with the first attribution.
	PolicyChanged int
}

// ErrOverflow is a sum too large to hold, which is refused rather than wrapped into a plausible smaller figure.
var ErrOverflow = errors.New("gpu-time sum overflows int64 GPU-nanoseconds")

// overlap is the length of [start, end) inside [from, to), and zero when they do not meet.
func overlap(start, end, from, to time.Time) time.Duration {
	if start.Before(from) {
		start = from
	}
	if end.After(to) {
		end = to
	}
	if !end.After(start) {
		return 0
	}
	return end.Sub(start)
}

func weigh(gpus int64, d time.Duration) (GPUNanos, error) {
	if d == 0 {
		return 0, nil
	}
	if gpus > math.MaxInt64/int64(d) {
		return 0, ErrOverflow
	}
	return GPUNanos(gpus * int64(d)), nil
}

func add(sum *GPUNanos, v GPUNanos) error {
	if *sum > math.MaxInt64-v {
		return ErrOverflow
	}
	*sum += v
	return nil
}

// Summarize totals the intervals per tenant for the half-open period [from, to).
//
// Each figure is clipped to the period, so an interval crossing a boundary is split between the periods on either
// side and their totals add up to the whole.
// Only observed intervals with a known first start enter Exact.
// Every other kind has an end or a start that no kubelet timestamp gives, so adding it would present a guess as a
// measurement.
// An open interval runs to now at the latest, because time that has not happened yet was held by nobody.
// The rows come back sorted by attribution, so the same rows always give the same output.
func Summarize(ivs []Interval, from, to, now time.Time) ([]Usage, error) {
	if !from.Before(to) {
		return nil, fmt.Errorf("the period [%s, %s) is empty", from.Format(time.RFC3339Nano), to.Format(time.RFC3339Nano))
	}
	by := map[Attribution]*Usage{}
	for _, iv := range ivs {
		var end time.Time
		switch iv.State {
		case StateObserved:
			end = iv.End
		case StateOpen:
			end = to
			if now.Before(end) {
				end = now
			}
		case StateUnobservedEnd, StateEndUnknown:
			// An end_unknown pod never seen running has no list time after its start, and contributes none.
			end = iv.LastSeenRunning
			if end.IsZero() {
				end = iv.Start
			}
		default:
			return nil, fmt.Errorf("interval %s has state %q, which this binary does not know how to count", iv.UID, iv.State)
		}
		// A pod that started inside the period is listed even when its counted time is zero, so that a pod whose
		// last sighting preceded its own start, by clock skew, or that was never seen running, is still counted.
		// Store.Intervals selects by the same rule.
		if !iv.Start.Before(to) || (!end.After(from) && iv.Start.Before(from)) {
			continue
		}
		v, err := weigh(iv.GPUs, overlap(iv.Start, end, from, to))
		if err != nil {
			return nil, fmt.Errorf("interval %s: %w", iv.UID, err)
		}
		u := by[iv.Attribution]
		if u == nil {
			u = &Usage{Attribution: iv.Attribution}
			by[iv.Attribution] = u
		}
		if iv.PolicyChanged {
			u.PolicyChanged++
		}
		switch {
		case iv.State == StateObserved && iv.StartIncomplete:
			err = add(&u.StartIncomplete, v)
			u.StartIncompleteCount++
		case iv.State == StateObserved:
			err = add(&u.Exact, v)
			u.Observed++
		case iv.State == StateOpen:
			err = add(&u.Provisional, v)
			u.Open++
		case iv.State == StateUnobservedEnd:
			err = add(&u.EstimateListTime, v)
			u.UnobservedEnd++
		default:
			err = add(&u.EstimateListTime, v)
			u.EndUnknown++
		}
		if err != nil {
			return nil, fmt.Errorf("tenant %q: %w", iv.Tenant, err)
		}
	}
	out := make([]Usage, 0, len(by))
	for _, u := range by {
		out = append(out, *u)
	}
	// Attributed tenants first, by name, then the unattributed reasons.
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i].Attribution, out[j].Attribution
		if (a.Unattributed == "") != (b.Unattributed == "") {
			return a.Unattributed == ""
		}
		if a.Tenant != b.Tenant {
			return a.Tenant < b.Tenant
		}
		return a.Unattributed < b.Unattributed
	})
	return out, nil
}
