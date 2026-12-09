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

package bench

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"sort"
	"sync"
	"time"
)

// RawRow is the durable per-request evidence recorded during replay.
//
// Every latency number a report makes comes from these client-side timestamps, never from a server-side metric, because the gateway's own histogram starts just before the proxy handoff and so is not TTFT (design spec "Benchmarking harness" section).
//
// A timed-out or failed request is still recorded, with ErrorKind set and the missing timestamps left zero, so a censored tail can be reported honestly instead of silently dropping the slow requests that matter most.
type RawRow struct {
	// Index ties this row back to its TraceRow.
	Index int `json:"index"`
	// Arm is the condition this replay measured, copied from the manifest so a merged raw file keeps arms separable.
	Arm string `json:"arm"`
	// Tenant is the sending tenant, copied from the trace.
	Tenant string `json:"tenant"`
	// IsNoisy marks contender traffic, copied from the trace so the report can split victim from neighbor.
	IsNoisy bool `json:"isNoisy"`
	// ScheduledOffsetMs is the trace's intended arrival offset, kept so a report can check the sender did not fall behind schedule.
	ScheduledOffsetMs int64 `json:"scheduledOffsetMs"`
	// SendUnixNanos is when the request was actually dispatched.
	//
	// The scheduler stamps it at dispatch and never waits for prior responses, so a slow backend cannot push this later than the schedule (which would be coordinated omission).
	SendUnixNanos int64 `json:"sendUnixNanos"`
	// FirstTokenUnixNanos is when the first response token arrived; zero if the request failed before any token.
	FirstTokenUnixNanos int64 `json:"firstTokenUnixNanos,omitempty"`
	// EndUnixNanos is when the response finished; zero if the request never completed.
	EndUnixNanos int64 `json:"endUnixNanos,omitempty"`
	// ReplayOriginUnixNanos is the instant the replay's schedule is offset from, so the dispatch lag of this row
	// (the gateway's arrival minus origin plus ScheduledOffsetMs) can be computed after the run.
	//
	// ReturnedUnixNanos is when the sender returned, on EVERY outcome: a timeout, a transport error and a
	// refusal included.
	// EndUnixNanos stays zero for those, because the report reads it as "completed"; the pilot's processing
	// window needs an end for all of them, or a final premium timeout would end the window 30 s early (design
	// page, "The window").
	//
	// Both are written only for a study that records replay timing, so every other study's rows keep their bytes.
	ReplayOriginUnixNanos int64 `json:"replayOriginUnixNanos,omitempty"`
	ReturnedUnixNanos     int64 `json:"returnedUnixNanos,omitempty"`
	// ContentGapsMicros is the gap before each content frame after the first, in microseconds, as the client saw them;
	// set only when the replay records timing.
	// A p99 over these is an inter-content-frame p99 of individual gaps, which a per-request average (end minus first,
	// over frames minus one) cannot give; it is a token gap only at one token per frame.
	ContentGapsMicros []int64 `json:"contentGapsMicros,omitempty"`
	// Clock is this request's timeline on the monotonic clock, which every latency is computed from when present.
	//
	// Absent on rows written before it existed, and on rows from a sender that reports no time.Time values; those keep the wall-clock arithmetic they were scored with.
	Clock *RequestClock `json:"clock,omitempty"`
	// Disposition is how this request ended: DispositionCompleted, DispositionUnterminated, DispositionUnsent, or the ErrorKind it failed with.
	//
	// Replay writes one on every row, including a scheduled request it never sent, so a recording can be reconciled against its trace.
	// Empty means the row predates it; such rows are read and scored exactly as they were.
	Disposition string `json:"disposition,omitempty"`
	// PromptLenChars is the prompt size in characters this request was generated at.
	//
	// It is on the ROW for the reason Study gives below: the report, the gates and the published documents
	// all read rows, and a trace's prompt length was recorded only on the manifest.
	// So a row on its own could not say which input level produced it, and EstInputTokens -- the only
	// trace of the length that reached the row -- is (chars+3)/4, which throws the length away and is
	// measured 36 percent low on a 200-character prompt and 30 percent high on a 40,000-character one.
	//
	// A study that varies the prompt length needs the level to survive into the evidence, because the
	// comparison it registers is BETWEEN levels: rows pooled by arm alone would merge two conditions that
	// differ in the only variable the study is about.
	// The manifest knows, and the manifests are gone by the time anything scores the rows.
	//
	// 0 means the row predates this field.
	// It is never a measured length: the generator refuses a trace whose tenant rows disagree about
	// their length, so a real row always carries a positive one.
	PromptLenChars int `json:"promptLenChars,omitempty"`
	// EstInputTokens is the gateway-style conservative estimate for this prompt, recorded so the report can measure admitted vs offered work for admission matching.
	EstInputTokens int `json:"estInputTokens"`
	// OutputTokens is the number of SSE frames that carried content, which is a token count only at one token per frame.
	//
	// The name and JSON key predate the distinction and are kept so every file already written still reads.
	// OutputCountContract decides whether a report counts this or EngineOutputTokens.
	OutputTokens int `json:"outputTokens"`
	// HTTPStatus is the response status; 0 when no response was received (a transport error or timeout).
	HTTPStatus int `json:"httpStatus"`
	// ErrorKind names the failure when the request did not complete normally, and is empty on success.
	//
	// It is a small closed vocabulary ("timeout", "transport", "rejected", "stream") so a report can bucket failures without parsing free text.
	ErrorKind string `json:"errorKind,omitempty"`
	// StreamTerminated says this response's stream sent its own end marker.
	//
	// On the ROW because the distinction cannot be recovered afterwards: until 2026-11-07 a truncated stream and
	// a complete one produced the same errorKind (none), the same httpStatus (200) and the same stamped times,
	// so in rows of that time only this field says whether the response actually finished.
	//
	// `omitempty` makes false and absent the same key in one row, so the record is read per file: rows written
	// before 2026-10-04 never carry it, and in a file where any row carries it an absent key means false.
	// ReadRawRows turns that into TerminationRecorded, and the report counts a completed row whose file never
	// recorded termination as unknown rather than as finished (review r7, 2026-11-07).
	// Since 2026-11-07 the sender also names a truncated stream in ErrorKind, so new rows do not rest on this.
	StreamTerminated bool `json:"streamTerminated,omitempty"`
	// TerminationRecorded says the file this row came from recorded StreamTerminated, so false means truncated.
	// It is derived by ReadRawRows from the file, never stored, so a row round-trips through a file unchanged.
	// Replay sets it on the rows it writes, which carry a disposition, so a row read back equals the row written.
	TerminationRecorded bool `json:"-"`
	// StreamError is the engine's in-band failure text, verbatim, empty when it sent none.
	StreamError string `json:"streamError,omitempty"`
	// Study is the pre-registered experiment this row belongs to, copied from the manifest.
	//
	// It is on the ROW and not only on the manifest because the report reads rows, not manifests.
	// A study recorded only in a manifest would be a label nothing downstream can see, and the mixing
	// it is meant to prevent happens at exactly the point the manifests are already gone.
	//
	// Empty means the row predates studies and is read as StudyM5BGateway.
	Study string `json:"study,omitempty"`
	// Priority is the scheduling priority this request carried, or nil if it carried none.
	//
	// It is recorded because otherwise the treatment is invisible in the evidence.
	// Two replays of one manifest, one with priorities and one without, produced rows identical in study,
	// arm, checksum and tolerance -- so the report pooled them as repetitions of the same condition,
	// which is precisely the comparison the priority arm exists to avoid making.
	//
	// A pointer for the same reason the request body uses one: 0 is vLLM's most urgent value, so a plain
	// int cannot distinguish "most urgent" from "not set".
	Priority *int `json:"priority,omitempty"`
	// RequestID is the X-Request-Id the request was sent with, empty when the run sent none.
	//
	// The engine's own records carry it, so a client row and the engine's steps join on it rather than on timing.
	RequestID string `json:"requestId,omitempty"`
	// TraceChecksum is the sha256 of the trace this row replayed, copied from the frozen manifest.
	//
	// The report asserts the contended arms all carry one checksum, so it can prove they replayed identical traffic rather than trusting operator discipline.
	TraceChecksum string `json:"traceChecksum,omitempty"`
	// LongThreshold is the eligible-population token threshold in effect, copied from the manifest.
	//
	// The report measures admitted-work over this same threshold, so if the paid run tuned it the report cannot silently score a different population than the guard gated.
	LongThreshold int `json:"longThreshold,omitempty"`
	// ExactInputTokens is the trace's measured count for this prompt, carried through so a refused request
	// still contributes to the offered side of the admitted-work fraction.
	ExactInputTokens int `json:"exactInputTokens,omitempty"`
	// EngineOutputTokens is the engine's own count of what it generated, zero when it reported none.
	//
	// OutputTokens beside it counts SSE frames that carried content.
	// The two agree only while the server emits one token per frame, and a server that batches would
	// halve every throughput number and tenant share this harness reports while the GPU did exactly the
	// same work.
	// Both are recorded so the disagreement is visible in the evidence rather than absent from it.
	EngineOutputTokens int `json:"engineOutputTokens,omitempty"`
	// EngineUsageReported says whether the response carried the engine's usage chunk, apart from the counts in it.
	//
	// Without it a missing usage chunk, a zero count and a dropped negative count were the same absent key.
	// Nil means the row predates it or the request was never sent; Replay sets it on every sent row.
	EngineUsageReported *bool `json:"engineUsageReported,omitempty"`
	// EngineInputTokens is what the engine itself reported for this request, when it answered one.
	//
	// It exists to check ExactInputTokens rather than to replace it: the trace's value is measured once per
	// prompt length, and this is measured on every admitted request, so a disagreement means the trace was
	// stamped against a different tokenizer or a different prompt than the one that ran.
	EngineInputTokens int `json:"engineInputTokens,omitempty"`
	// FinishReason is why the ENGINE stopped generating this response, verbatim as it reported it.
	//
	// vLLM sends "length" when the output cap cut the response and "stop" when the model ended on its own,
	// on the final SSE chunk.
	// It was arriving and being discarded: the chunk struct declared only the content delta, so every row
	// recorded the same silence whether the cap truncated the answer or the model finished.
	// The output cap is one of the five load quantities this study freezes, which makes "the cap was not
	// reached" a claim the evidence could not support in either direction.
	//
	// Empty is its own fact and NOT "stop": it means the engine reported no reason, or no response arrived
	// at all.
	// A report that reads empty as a normal stop would turn an instrument gap into a measurement.
	FinishReason string `json:"finishReason,omitempty"`
	// OutputSHA256 is the sha256 of the response's content text, a diagnostic the version study records and never compares.
	//
	// Greedy decoding need not give the same text across releases or batch schedules, so a difference is reported, not scored.
	OutputSHA256 string `json:"outputSHA256,omitempty"`
	// BackendState is the pressure reading the guard's decision was made from, verbatim as the gateway
	// reported it: "kv=0.834,waiting=7,engaged=0,fresh=1".
	//
	// Kept as the gateway's own string rather than parsed into fields here, so the evidence records what was
	// said rather than this package's reading of it, and a format change shows up as an unparseable value
	// instead of silently becoming zeros.
	BackendState string `json:"backendState,omitempty"`
	// Tier and AdmissionReason are what the GATEWAY decided, read off its response rather than assumed here.
	//
	// AdmissionReason is recorded for admits as well as refusals, because arm C admits for four different
	// reasons and two of them mean the guard was not working: a backend it never registered, and telemetry
	// too stale to read.
	// A run spent entirely in that bypass is arm A wearing arm C's name.
	//
	// Both were absent from the 2026-09-03 evidence and both had to be reconstructed months later from
	// configuration the evidence did not contain.
	// Tier decides membership of the eligible population -- the gateway gates on tier == standard AND the
	// threshold, while a report with no tier could only read the threshold.
	// AdmissionReason separates a bucket that is momentarily empty from a request larger than the bucket can
	// ever hold, which is the difference between a tuning that is tight and one that is broken.
	//
	// Empty on evidence written before the gateway reported them, and every consumer treats empty as
	// "not recorded" rather than as a value, so old runs keep scoring the way they did.
	Tier            string `json:"tier,omitempty"`
	AdmissionReason string `json:"admissionReason,omitempty"`
	// EnginePriority is the X-Engine-Priority the gateway answered with, verbatim: the priority it bound, or empty
	// when it bound none.
	//
	// Priority above is what this client asked for.
	// Where the gateway binds by tier it overwrites that, so the treatment a request actually got is only in the
	// response; a study whose arms differ in binding needs it per row.
	EnginePriority string `json:"enginePriority,omitempty"`
	// RoutingPolicy, RoutedBackend, RoutingReason and RoutingMatch are the gateway's X-Routing-* headers verbatim: the
	// policy in force, the backend it chose as namespace/name, why, and under PrefixAffinity the whole chunks matched
	// over the chunks hashed.
	// Empty when the gateway routed by its default ordering, which sets none of them.
	//
	// A routing study's per-backend endpoints are read from here, and checked against each engine's own request count,
	// because nothing else on the client side can say which engine served a request.
	RoutingPolicy string `json:"routingPolicy,omitempty"`
	RoutedBackend string `json:"routedBackend,omitempty"`
	RoutingReason string `json:"routingReason,omitempty"`
	RoutingMatch  string `json:"routingMatch,omitempty"`
	// RoutingLoad is X-Routing-Load: the outstanding counts on the chosen and the least loaded backend at the decision.
	RoutingLoad string `json:"routingLoad,omitempty"`
	// RoutingPending is X-Routing-Pending: under PendingPrefill, the pending prefill tokens on the chosen and the least
	// pending backend at the decision, and this request's charge.
	// It is the only record of what a PendingPrefill decision read, so a study can tell a pick made on a load the
	// gateway saw from one its client-side reconstruction would infer.
	// Empty under every other policy, which sets no such header.
	RoutingPending string `json:"routingPending,omitempty"`
	// MatchTolerance is the pre-registered admission-match tolerance, copied from the manifest.
	//
	// The report reads it from here rather than a CLI default, so the frozen tolerance cannot be loosened after the fact.
	MatchTolerance float64 `json:"matchTolerance,omitempty"`
}

// TTFTNanos returns the time to first token, or (0,false) when no first token was recorded.
//
// The unix stamps decide whether the events happened, as they always have; the monotonic clock, when the row carries it, decides how far apart they were.
func (r RawRow) TTFTNanos() (int64, bool) {
	if r.SendUnixNanos == 0 || r.FirstTokenUnixNanos == 0 {
		return 0, false
	}
	if r.Clock != nil && r.Clock.FirstContentNanos != nil {
		return clockSpan(r.Clock.SendNanos, r.Clock.FirstContentNanos)
	}
	return r.FirstTokenUnixNanos - r.SendUnixNanos, true
}

// E2ENanos returns the end-to-end latency, or (0,false) when the request never completed.
func (r RawRow) E2ENanos() (int64, bool) {
	if r.SendUnixNanos == 0 || r.EndUnixNanos == 0 {
		return 0, false
	}
	if r.Clock != nil && r.Clock.EndNanos != nil {
		return clockSpan(r.Clock.SendNanos, r.Clock.EndNanos)
	}
	return r.EndUnixNanos - r.SendUnixNanos, true
}

// SendResult is what a Sender reports back about one dispatched request.
type SendResult struct {
	// FirstTokenUnixNanos is when the first token arrived; zero if none did.
	FirstTokenUnixNanos int64
	// EndUnixNanos is when the response finished; zero if it never did.
	EndUnixNanos int64
	// FirstContentAt, LastContentAt and EndAt are the same instants as the unix stamps, as values that keep Go's monotonic reading.
	//
	// Replay measures every elapsed time from them, so a sender must take them from time.Now and never rebuild them from unix nanoseconds.
	// Zero means the event did not happen, or the sender does not report them, and the row then keeps the wall-clock arithmetic.
	FirstContentAt, LastContentAt, EndAt time.Time
	// TransportWriteAt, UsageAt and DoneAt are when the request was fully written, and when the usage trailer and [DONE] arrived; zero when not observed.
	TransportWriteAt, UsageAt, DoneAt time.Time
	// ContentAt is every content frame's arrival, kept only when the sender was asked to.
	ContentAt []time.Time
	// OutputTokens is the number of SSE frames that carried content; EngineOutputTokens is the token count.
	OutputTokens int
	// PromptTokens is the engine's own count of the prompt, zero when it reported none.
	PromptTokens int
	// EngineOutputTokens is the engine's own count of what it generated, zero when it reported none.
	EngineOutputTokens int
	// UsageReported says the stream carried a usage chunk at all, whatever counts it held.
	UsageReported bool
	// OutputSHA256 is the sha256 of the content the stream delivered, in order; empty when none arrived.
	OutputSHA256 string
	// FinishReason is why the engine stopped, empty when it reported none.
	//
	// Empty and "stop" are different facts: the first means nothing said, the second means the model
	// ended on its own.
	// A report must not read the first as the second.
	FinishReason string
	// BackendState is the gateway's report of the pressure its decision used, empty when it reported none.
	BackendState string
	// HTTPStatus is the response status; 0 for a transport error or timeout.
	HTTPStatus int
	// ErrorKind names the failure, empty on success.
	ErrorKind string
	// StreamTerminated says the stream sent its own end marker, "data: [DONE]".
	//
	// A stream that stops arriving looks exactly like one that finished: the scanner returns no error at
	// EOF, so ErrorKind stays empty and the row reads as a completion.
	// Measured 2026-10-04 -- a clean stream, one cut off before [DONE], and one carrying an error object
	// all returned ErrorKind "", one output token and a stamped first-token time.
	// This is the field that tells them apart, and it is false rather than an error because a truncated
	// response is a FACT about the response, not a verdict on it: the report decides what to do with it.
	StreamTerminated bool
	// StreamError is the engine's own in-band failure text, verbatim, empty when it sent none.
	//
	// Kept beside ErrorKind rather than inside it because ErrorKind is a closed vocabulary the report
	// buckets by, and the engine's words are not.
	// An SSE frame carrying {"error": {...}} is valid JSON, so it unmarshalled into a struct with no
	// matching field and was dropped -- the request then finished as an ordinary success, with HTTP 200,
	// because the headers had already been sent when the engine failed.
	StreamError string
	// Tier and AdmissionReason are what the gateway reported about its own admission decision.
	//
	// Empty against a gateway that does not report them, which is how evidence written before it did is
	// distinguished from a gateway that decided "no tier".
	Tier            string
	AdmissionReason string
	// EnginePriority is the response's X-Engine-Priority, empty when the gateway sent none.
	EnginePriority string
	// RoutingPolicy, RoutedBackend, RoutingReason and RoutingMatch are the response's X-Routing-* headers.
	RoutingPolicy, RoutedBackend, RoutingReason, RoutingMatch, RoutingLoad, RoutingPending string
}

// Sender dispatches one request and reports its raw result.
//
// It is an interface so the open-loop scheduler can be tested against an in-memory stub, including a deliberately slow one, without a real gateway or backend.
type Sender interface {
	// Send performs the request described by row and returns its timing result.
	//
	// The stamp argument is the moment the scheduler dispatched the request, so a Sender that cannot itself observe first-token time can still return timestamps on the same clock the scheduler used.
	Send(ctx context.Context, row TraceRow, sendUnixNanos int64) SendResult
}

// ReplayOptions configure a replay run.
type ReplayOptions struct {
	// Study and Arm are copied into every RawRow.
	Study string
	Arm   string
	// Priorities is the tenant-to-priority map the sender was given, stamped per row so the treatment is
	// part of the evidence rather than only of the run log.
	Priorities map[string]int
	// RequestIDPrefix is the sender's (see HTTPSender.SetRequestIDPrefix), stamped per row through RequestIDFor.
	RequestIDPrefix string
	// TraceChecksum, LongThreshold, and MatchTolerance are the frozen manifest provenance stamped into every RawRow, so the report can enforce trace identity and read the pre-registered knobs from the evidence itself.
	TraceChecksum  string
	LongThreshold  int
	MatchTolerance float64
	// EstInputTokens estimates a prompt's input tokens the same way the gateway does, so admitted-work can be measured; when nil, a default ceiling-of-chars/4 estimate is used.
	EstInputTokens func(promptLenChars int) int
	// RecordTiming stamps ReplayOriginUnixNanos and ReturnedUnixNanos on every row.
	RecordTiming bool
	// OnRow, when set, is given each row as soon as its request ends, one call at a time, so the row can leave
	// the instance before the replay does (design page, "Rows leave the instance as they are written").
	// It runs after the row's stamps are taken, so it cannot move any of them.
	OnRow func(RawRow)
	// clock and sleepUntil are injected only by tests; production uses the wall clock.
	clock      func() time.Time
	sleepUntil func(ctx context.Context, t time.Time)
}

// ValidateMatchTolerance refuses an admission-match tolerance the report could not apply.
//
// The tolerance is stamped on every row and the report reads it back from there, so it has to be checked before the first request rather than after.
// A NaN parsed from the manifest survived until encoding/json refused to marshal the first row, which is after the paid replay had run.
// It is a fraction of offered work, so a value outside [0, 1] names no tolerance either.
func ValidateMatchTolerance(tol float64) error {
	if math.IsNaN(tol) || math.IsInf(tol, 0) || tol < 0 || tol > 1 {
		return fmt.Errorf("matchTolerance must be a finite fraction in [0, 1], got %g", tol)
	}
	return nil
}

// Replay sends every request in trace against sender at its scheduled offset and returns the raw evidence.
//
// The load is open-loop: the scheduler sleeps until each request's offset and then dispatches it on its own goroutine, never waiting for earlier responses to return.
//
// A slow or hung backend therefore delays only its own row's completion timestamps, not the send times of the requests that follow it, which is the property that keeps a p99 measurement honest.
func Replay(ctx context.Context, sender Sender, trace []TraceRow, opts ReplayOptions) []RawRow {
	clock := opts.clock
	if clock == nil {
		clock = time.Now
	}
	sleepUntil := opts.sleepUntil
	if sleepUntil == nil {
		sleepUntil = wallSleepUntil
	}
	estInput := opts.EstInputTokens
	if estInput == nil {
		estInput = defaultEstInputTokens
	}

	rows := make([]RawRow, len(trace))
	var wg sync.WaitGroup
	var onRowMu sync.Mutex
	emit := func(r RawRow) {
		if opts.OnRow != nil {
			onRowMu.Lock()
			opts.OnRow(r)
			onRowMu.Unlock()
		}
	}
	start := clock()
	scheduled := func(tr TraceRow) RawRow {
		return RawRow{
			Index:             tr.Index,
			Study:             opts.Study,
			Arm:               opts.Arm,
			Priority:          priorityFor(opts.Priorities, tr.Tenant),
			RequestID:         RequestIDFor(opts.RequestIDPrefix, tr.Index),
			Tenant:            tr.Tenant,
			IsNoisy:           tr.IsNoisy,
			ScheduledOffsetMs: tr.OffsetMs,
			PromptLenChars:    tr.PromptLenChars,
			EstInputTokens:    estInput(tr.PromptLenChars),
			ExactInputTokens:  tr.ExactInputTokens,
			TraceChecksum:     opts.TraceChecksum,
			LongThreshold:     opts.LongThreshold,
			MatchTolerance:    opts.MatchTolerance,
			// Every row this replay writes has a disposition, which records whether its stream ended.
			TerminationRecorded: true,
		}
	}

	dispatched := 0
	for i, tr := range trace {
		fireAt := start.Add(time.Duration(tr.OffsetMs) * time.Millisecond)
		sleepUntil(ctx, fireAt)
		if ctx.Err() != nil {
			// The run was cancelled; the requests not yet sent are recorded below as unsent.
			break
		}
		dispatched++

		wg.Add(1)
		go func(i int, tr TraceRow) {
			defer wg.Done()
			sendAt := clock()
			sendNanos := sendAt.UnixNano()
			res := sender.Send(ctx, tr, sendNanos)
			// Taken on every outcome, before anything else is done with the result, so recording cannot delay it.
			returnedAt := clock()
			var origin, returned int64
			var gaps []int64
			if opts.RecordTiming {
				origin, returned = start.UnixNano(), returnedAt.UnixNano()
				// Sub on the frames' own time.Time values, so a wall step between two frames cannot become a gap.
				for k := 1; k < len(res.ContentAt); k++ {
					gaps = append(gaps, res.ContentAt[k].Sub(res.ContentAt[k-1]).Microseconds())
				}
			}
			r := scheduled(tr)
			r.ReplayOriginUnixNanos = origin
			r.ReturnedUnixNanos = returned
			r.ContentGapsMicros = gaps
			r.Clock = &RequestClock{
				OriginUnixNanos: start.UnixNano(),
				// fireAt is start plus the trace offset, so it keeps start's monotonic reading.
				IntendedNanos:       elapsedSince(start, fireAt),
				SendNanos:           elapsedSince(start, sendAt),
				TransportWriteNanos: elapsedSince(start, res.TransportWriteAt),
				FirstContentNanos:   elapsedSince(start, res.FirstContentAt),
				LastContentNanos:    elapsedSince(start, res.LastContentAt),
				UsageNanos:          elapsedSince(start, res.UsageAt),
				DoneNanos:           elapsedSince(start, res.DoneAt),
				EndNanos:            elapsedSince(start, res.EndAt),
				TerminalNanos:       elapsedSince(start, returnedAt),
			}
			r.Disposition = DispositionOf(res)
			r.SendUnixNanos = sendNanos
			r.FirstTokenUnixNanos = res.FirstTokenUnixNanos
			r.EndUnixNanos = res.EndUnixNanos
			r.EngineInputTokens = res.PromptTokens
			r.EngineOutputTokens = res.EngineOutputTokens
			r.EngineUsageReported = &res.UsageReported
			r.FinishReason = res.FinishReason
			r.OutputSHA256 = res.OutputSHA256
			r.BackendState = res.BackendState
			r.OutputTokens = res.OutputTokens
			r.HTTPStatus = res.HTTPStatus
			r.ErrorKind = res.ErrorKind
			r.StreamTerminated = res.StreamTerminated
			r.StreamError = res.StreamError
			r.Tier = res.Tier
			r.AdmissionReason = res.AdmissionReason
			r.EnginePriority = res.EnginePriority
			r.RoutingPolicy = res.RoutingPolicy
			r.RoutedBackend = res.RoutedBackend
			r.RoutingReason = res.RoutingReason
			r.RoutingMatch = res.RoutingMatch
			r.RoutingLoad = res.RoutingLoad
			r.RoutingPending = res.RoutingPending
			rows[i] = r
			emit(r)
		}(i, tr)
	}

	// Every request the cancellation kept from being sent still gets its row, so the recording accounts for the whole trace.
	// Dropping them made a run that stopped halfway indistinguishable from a shorter trace.
	if dispatched < len(trace) {
		stoppedAt := clock()
		for i := dispatched; i < len(trace); i++ {
			r := scheduled(trace[i])
			r.ErrorKind = DispositionUnsent
			r.Disposition = DispositionUnsent
			r.Clock = &RequestClock{OriginUnixNanos: start.UnixNano(), TerminalNanos: elapsedSince(start, stoppedAt)}
			rows[i] = r
			emit(r)
		}
	}

	wg.Wait()
	return rows
}

// wallSleepUntil blocks until t, or until ctx is done, using the real clock.
func wallSleepUntil(ctx context.Context, t time.Time) {
	d := time.Until(t)
	if d <= 0 {
		return
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
	}
}

// defaultEstInputTokens mirrors the gateway's conservative ceiling-of-bytes/4 estimate.
func defaultEstInputTokens(promptLenChars int) int {
	return EstInputTokensForChars(promptLenChars)
}

// EstInputTokensForChars is the gateway's ceiling-of-bytes/4 input estimate, exported for the offline
// simulation that freezes arm B's bucket tuning.
//
// It is exported rather than copied because the simulation decides which rows the guard would have called
// eligible, and a second copy of this arithmetic would answer that question its own way the first time either
// side changed.
func EstInputTokensForChars(promptLenChars int) int {
	return (promptLenChars + 3) / 4
}

// WriteRawRows serializes rows as JSON Lines, the durable evidence file.
func WriteRawRows(w io.Writer, rows []RawRow) error {
	bw := bufio.NewWriter(w)
	for _, r := range rows {
		b, err := json.Marshal(r)
		if err != nil {
			return fmt.Errorf("marshal raw row %d: %w", r.Index, err)
		}
		if _, err := bw.Write(b); err != nil {
			return fmt.Errorf("write raw row %d: %w", r.Index, err)
		}
		if err := bw.WriteByte('\n'); err != nil {
			return fmt.Errorf("write raw row %d newline: %w", r.Index, err)
		}
	}
	return bw.Flush()
}

// ReadRawRows parses a JSON Lines raw-evidence file produced by WriteRawRows.
func ReadRawRows(r io.Reader) ([]RawRow, error) {
	var rows []RawRow
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	recorded := false
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var row RawRow
		if err := json.Unmarshal(line, &row); err != nil {
			return nil, fmt.Errorf("parse raw row: %w", err)
		}
		var key struct {
			StreamTerminated *bool `json:"streamTerminated"`
		}
		if err := json.Unmarshal(line, &key); err != nil {
			return nil, fmt.Errorf("parse raw row: %w", err)
		}
		recorded = recorded || key.StreamTerminated != nil
		rows = append(rows, row)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("read raw rows: %w", err)
	}
	// One row carrying the key shows the harness recorded termination for the whole file, so on the rows of a file written with omitempty an absent
	// key is false; a file with no such row predates the field.
	// A row with a disposition was written by a sender whose outcome already says whether its stream ended, so it is recorded whatever the file says.
	for i := range rows {
		rows[i].TerminationRecorded = recorded || rows[i].Disposition != ""
	}
	if err := validateRecordedRows(rows); err != nil {
		return nil, err
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].Index < rows[j].Index })
	return rows, nil
}

// priorityFor returns a copy of the priority this tenant's requests carried, or nil when none was sent.
//
// A copy, because the value is stored on every row and a shared pointer would make one edit rewrite the
// whole run's evidence.
func priorityFor(priorities map[string]int, tenant string) *int {
	if priorities == nil {
		return nil
	}
	v, ok := priorities[tenant]
	if !ok {
		return nil
	}
	return &v
}
