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
package sloledger

import (
	"fmt"
	"math"
	"math/rand"
	"os"
	"regexp"
	"strings"
	"testing"
)

const (
	G = Good
	B = Bad
	E = Excluded
	U = Unknown
)

// story is one request as the test knows it happened, and the verdicts the design gives it.
type story struct {
	name string
	// client is the client's outcome word, empty when the client has no row for the request.
	client  string
	cDone   bool
	cStatus int
	// cNoID is a row whose request got no response headers, so the client never learned its id.
	cNoID bool
	// gw is the gateway's outcome word, "inflight" for an arrive line with no end, or empty for no line at all.
	gw string
	// waitMs is the first content's wait, 0 for a stream without content; gapMs and trailMs are the longest gap and the wait after the last content.
	waitMs, gapMs, trailMs int64
	want                   [numObjectives]Verdict
	why                    string
}

// The recorded incident of the issue, one request of each kind.
var stories = []story{
	{name: "complete and on time", client: "completed", cDone: true, cStatus: 200, gw: "complete", waitMs: 300, gapMs: 100, trailMs: 10,
		want: [4]Verdict{G, G, G, G}, why: WhyAgreed},
	// The case a status cannot show: both records hold a 200.
	{name: "cut after content under a 200", client: "stream_cut", cStatus: 200, gw: "cut_after_content", waitMs: 300, gapMs: 100, trailMs: 10,
		want: [4]Verdict{B, G, G, B}, why: WhyAgreed},
	{name: "cut before content under a 200", client: "stream_cut", cStatus: 200, gw: "cut_before_content",
		want: [4]Verdict{B, E, E, B}, why: WhyAgreed},
	{name: "engine error event under a 200", client: "stream_cut", cDone: true, cStatus: 200, gw: "engine_error", waitMs: 300,
		want: [4]Verdict{B, G, G, B}, why: WhyGatewayDecided},
	{name: "a 5xx", client: "http_5xx", cStatus: 502, gw: "failed", want: [4]Verdict{B, E, E, B}, why: WhyAgreed},
	{name: "refused", client: "http_429", cStatus: 429, gw: "refused", want: [4]Verdict{E, E, E, E}, why: WhyAgreed},
	{name: "late first content", client: "completed", cDone: true, cStatus: 200, gw: "complete", waitMs: 2000, gapMs: 100, trailMs: 10,
		want: [4]Verdict{G, B, G, B}, why: WhyAgreed},
	{name: "first content exactly at the bar", client: "completed", cDone: true, cStatus: 200, gw: "complete", waitMs: 1500, gapMs: 5000, trailMs: 5000,
		want: [4]Verdict{G, G, G, G}, why: WhyAgreed},
	{name: "a stall between chunks", client: "completed", cDone: true, cStatus: 200, gw: "complete", waitMs: 300, gapMs: 5001, trailMs: 10,
		want: [4]Verdict{G, G, B, B}, why: WhyAgreed},
	{name: "a stall the client ended by leaving", client: "timeout", cStatus: 200, gw: "client_left", waitMs: 300, gapMs: 100, trailMs: 8000,
		want: [4]Verdict{E, G, B, B}, why: WhyAgreed},
	{name: "a client that left by itself", client: "timeout", cStatus: 200, gw: "client_left", waitMs: 300, gapMs: 100, trailMs: 100,
		want: [4]Verdict{E, G, G, E}, why: WhyAgreed},
	{name: "a client that left early with nothing", client: "timeout", gw: "client_left", want: [4]Verdict{E, E, E, E}, why: WhyAgreed},
	{name: "a client that left late with nothing", client: "timeout", gw: "client_left_late", want: [4]Verdict{E, B, E, B}, why: WhyAgreed},
	{name: "an answer of tool calls only", client: "stream_cut", cDone: true, cStatus: 200, gw: "complete",
		want: [4]Verdict{G, E, E, G}, why: WhyGatewayDecided},
	{name: "a 404 the caller caused", client: "http_other", cStatus: 404, gw: "caller_error", want: [4]Verdict{E, E, E, E}, why: WhyGatewayDecided},
	{name: "a 404 an engine caused", client: "http_other", cStatus: 404, gw: "failed", want: [4]Verdict{B, E, E, B}, why: WhyGatewayDecided},
	{name: "a compressed answer", client: "completed", cDone: true, cStatus: 200, gw: "unknown", want: [4]Verdict{G, U, U, U}, why: WhyClientOnly},
	{name: "the records disagree", client: "completed", cDone: true, cStatus: 200, gw: "cut_after_content", waitMs: 300,
		want: [4]Verdict{U, U, U, U}, why: WhyDisagree},
	{name: "the client lost an answer the gateway delivered", client: "transport", gw: "complete", waitMs: 300,
		want: [4]Verdict{U, U, U, U}, why: WhyNoAnswer},
	// The killed gateway: its requests have an arrive line and no end.
	{name: "killed gateway, the client saw its stream cut", client: "stream_cut", cStatus: 200, gw: "inflight",
		want: [4]Verdict{B, U, U, B}, why: WhyClientOnly},
	{name: "killed gateway, the client saw a 5xx from what was in front", client: "http_5xx", cStatus: 502, gw: "inflight",
		want: [4]Verdict{B, E, E, B}, why: WhyClientOnly},
	{name: "killed gateway, the client could not tell", client: "stream_cut", cDone: true, cStatus: 200, gw: "inflight",
		want: [4]Verdict{U, U, U, U}, why: WhyClientUndecided},
	{name: "a request no gateway recorded", client: "completed", cDone: true, cStatus: 200, want: [4]Verdict{G, U, U, U}, why: WhyClientOnly},
	{name: "a refusal no gateway recorded", client: "http_429", cStatus: 429, want: [4]Verdict{E, E, E, E}, why: WhyClientOnly},
	// Requests of a caller that keeps no list.
	{name: "no client row, complete", gw: "complete", waitMs: 300, gapMs: 100, trailMs: 10, want: [4]Verdict{G, G, G, G}, why: WhyGatewayOnly},
	{name: "no client row, cut", gw: "cut_after_content", waitMs: 300, trailMs: 10, want: [4]Verdict{B, G, G, B}, why: WhyGatewayOnly},
	{name: "no client row, in flight on a killed gateway", gw: "inflight", want: [4]Verdict{U, U, U, U}, why: WhyInFlight},
}

// noAnswer is the row of a client that got nothing back, which carries no id, beside the arrive line of the same request.
// The two cannot be paired, so they are two unknowns and the gateway's is no longer its own witness.
var noAnswer = story{name: "killed gateway, the client saw nothing", client: "transport", cNoID: true, gw: "inflight"}

// set writes stories as the two record files.
type set struct {
	gateway, client []string
	n               int
	// base moves each clock by its own amount, which must change nothing.
	gwBase, clientBaseMs int64
}

func (s *set) add(st story) string {
	s.n++
	id := fmt.Sprintf("req-%04d", s.n)
	if st.client != "" {
		rid := id
		if st.cNoID {
			rid = ""
		}
		s.client = append(s.client, fmt.Sprintf(`{"step":0,"seq":%d,"sent_unix_ms":%d,"status":%d,"outcome":%q,"done":%t,"attempts":1,"request_id":%q}`,
			s.n, s.clientBaseMs+int64(s.n)*10, st.cStatus, st.client, st.cDone, rid))
	}
	if st.gw == "" {
		return id
	}
	entered := s.gwBase + int64(s.n)*10_000_000
	s.gateway = append(s.gateway, fmt.Sprintf(`{"ev":"arrive","requestId":%q,"tenant":"t","arrivedUnixNanos":%d,"stream":true}`, id, entered+1000))
	if st.gw == "inflight" {
		return id
	}
	done := fmt.Sprintf(`{"ev":"done","requestId":%q,"tenant":"t","status":200,"enteredUnixNanos":%d,"streamOutcome":%q,"model":"m"`, id, entered, st.gw)
	ended := entered + 1_000_000
	if st.waitMs > 0 {
		first := entered + st.waitMs*1_000_000
		last := first + st.gapMs*1_000_000
		ended = last + st.trailMs*1_000_000
		done += fmt.Sprintf(`,"firstContentUnixNanos":%d,"firstContentWaitNanos":%d,"maxContentGapNanos":%d,"lastContentUnixNanos":%d`,
			first, st.waitMs*1_000_000, st.gapMs*1_000_000, last)
	}
	// The handler returns well after the stream ended, as it does when an engine holds its connection open.
	s.gateway = append(s.gateway, done+fmt.Sprintf(`,"streamEndedUnixNanos":%d,"endedUnixNanos":%d}`, ended, ended+20_000_000_000))
	return id
}

func text(lines []string) string {
	if len(lines) == 0 {
		return ""
	}
	return strings.Join(lines, "\n") + "\n"
}

// score reads the set through the readers, as the command does.
func (s *set) score(t *testing.T, written int) *Result {
	t.Helper()
	return scoreText(t, text(s.gateway), text(s.client), written, s.gateway != nil, s.client != nil)
}

func scoreText(t *testing.T, gateway, client string, written int, hasGateway, hasClient bool) *Result {
	t.Helper()
	var gw *GatewayRecords
	if hasGateway {
		gw = &GatewayRecords{}
		if err := gw.Add("gateway", strings.NewReader(gateway)); err != nil {
			t.Fatal(err)
		}
	}
	var c *ClientRecords
	if hasClient {
		var meta *strings.Reader
		var err error
		if written >= 0 {
			meta = strings.NewReader(fmt.Sprintf(`{"rows_written":%d}`, written))
			c, err = ReadClient("client", strings.NewReader(client), meta)
		} else {
			c, err = ReadClient("client", strings.NewReader(client), nil)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	return Score(gw, c)
}

func TestEveryKindOfRequestGetsTheVerdictsOfTheDesign(t *testing.T) {
	for _, st := range stories {
		t.Run(st.name, func(t *testing.T) {
			s := &set{}
			id := s.add(st)
			res := s.score(t, -1)
			if len(res.Requests) != 1 {
				t.Fatalf("got %d requests, want the one that was sent: %+v", len(res.Requests), res.Requests)
			}
			got := res.Requests[0]
			if got.V != st.want || got.Why != st.why || got.ID != id {
				t.Fatalf("got %v because %q for %s, want %v because %q", got.V, got.Why, got.ID, st.want, st.why)
			}
		})
	}
}

// The trap of the issue: an availability computed from the requests the server finished loses the worst ones.
func TestARequestOnAKilledGatewayStaysInTheTotal(t *testing.T) {
	s := &set{}
	for range 99 {
		s.add(stories[0])
	}
	s.add(noAnswer)
	res := s.score(t, -1)
	c := res.Counts[Completion]
	if c.Good != 99 || c.Bad != 0 || c.Unknown != 2 || len(res.Requests) != 101 {
		t.Fatalf("got %+v over %d requests, want 99 good and the lost request as two unknowns, the row and the arrive line", c, len(res.Requests))
	}
	if res.Why[WhyNoAnswer] != 1 || res.Why[WhyUnpaired] != 1 {
		t.Fatalf("reasons %v, want one row without an answer and one handling that cannot be paired", res.Why)
	}
	b := res.Budget()
	if got := b.Objectives[Completion]; got.Result != NoResult || *got.LossLower != 0 || *got.LossUpper != 2.0/101 {
		t.Fatalf("completion is %s between %v and %v, want NO RESULT between 0 and 2/101", got.Result, *got.LossLower, *got.LossUpper)
	}
	if b.State != StateUnknown || !b.Freeze {
		t.Fatalf("state %s freeze %t, want unknown and frozen", b.State, b.Freeze)
	}

	// The gateway's records alone say the same of it.
	alone := &set{}
	for range 99 {
		alone.add(story{gw: "complete", waitMs: 300, trailMs: 10})
	}
	alone.add(story{gw: "inflight"})
	if c := alone.score(t, -1).Counts[Completion]; c.Good != 99 || c.Unknown != 1 {
		t.Fatalf("got %+v from the gateway alone, want 99 good and 1 unknown", c)
	}
}

// A row without an id makes every gateway handling that has no row a possible twin of it.
func TestAnUnpairedHandlingIsNotItsOwnWitnessWhileARowCannotBePaired(t *testing.T) {
	s := &set{}
	s.add(story{gw: "complete", waitMs: 300, trailMs: 10})
	if c := s.score(t, -1).Counts[Completion]; c.Good != 1 {
		t.Fatalf("got %+v, want the gateway's word taken while no client is given", c)
	}
	s.add(story{client: "transport", cNoID: true})
	res := s.score(t, -1)
	if c := res.Counts[Completion]; c.Good != 0 || c.Unknown != 2 {
		t.Fatalf("got %+v, want both unknown: the row may be the request the gateway calls complete", c)
	}
}

// A row whose transport sent the request twice stands for two handlings and can be paired with one.
func TestARequestTheTransportReplayedLeavesItsOtherHandlingUnconfirmed(t *testing.T) {
	s := &set{}
	s.add(stories[0])
	s.add(story{gw: "failed"})
	if c := s.score(t, -1).Counts[Completion]; c.Good != 1 || c.Bad != 1 {
		t.Fatalf("got %+v, want the unpaired failure counted as another caller's request while every row is one attempt", c)
	}
	s.client[0] = strings.Replace(s.client[0], `"attempts":1`, `"attempts":2`, 1)
	if c := s.score(t, -1).Counts[Completion]; c.Good != 1 || c.Bad != 0 || c.Unknown != 1 {
		t.Fatalf("got %+v, want the unpaired failure unknown: it may be the first attempt of the request that then completed", c)
	}
}

// The review's case: two client rows are missing, and the two answers the gateway calls complete may be the ones they called cut.
func TestMissingClientRowsAreUnknownAndSoIsWhatTheyCouldHaveContradicted(t *testing.T) {
	s := &set{}
	for range 196 {
		s.add(stories[0])
	}
	whole := len(s.client)
	s.add(stories[0])
	s.add(stories[0])
	s.client = s.client[:whole]
	res := s.score(t, 198)
	c := res.Counts[Completion]
	if c.Good != 196 || c.Unknown != 4 || len(res.Requests) != 200 {
		t.Fatalf("got %+v over %d, want 196 good, two missing rows and two handlings nobody confirmed", c, len(res.Requests))
	}
	if got := res.Budget().Objectives[Completion].Result; got != NoResult {
		t.Fatalf("completion is %s, want NO RESULT", got)
	}
	// With every row there, the same records are 198 good.
	if c := s.score(t, 196).Counts[Completion]; c.Good != 198 || c.Unknown != 0 {
		t.Fatalf("got %+v with a complete client file, want 198 good", c)
	}
	if res := s.score(t, 195); len(res.Missing) != 1 {
		t.Fatalf("missing %v, want a refusal when the file holds more rows than were written", res.Missing)
	}
}

func TestDuplicatedAndRetriedRecords(t *testing.T) {
	s := &set{}
	for _, st := range stories {
		s.add(st)
	}
	want := s.score(t, -1)

	t.Run("a file given twice changes nothing", func(t *testing.T) {
		twice := scoreText(t, text(s.gateway)+text(s.gateway), text(s.client)+text(s.client), -1, true, true)
		if twice.Counts != want.Counts || len(twice.Requests) != len(want.Requests) {
			t.Fatalf("got %+v over %d, want %+v over %d", twice.Counts, len(twice.Requests), want.Counts, len(want.Requests))
		}
	})
	t.Run("the order of the lines changes nothing", func(t *testing.T) {
		r := rand.New(rand.NewSource(1))
		gw, cl := append([]string{}, s.gateway...), append([]string{}, s.client...)
		r.Shuffle(len(gw), func(i, j int) { gw[i], gw[j] = gw[j], gw[i] })
		r.Shuffle(len(cl), func(i, j int) { cl[i], cl[j] = cl[j], cl[i] })
		if got := scoreText(t, text(gw), text(cl), -1, true, true); got.Counts != want.Counts {
			t.Fatalf("got %+v, want %+v", got.Counts, want.Counts)
		}
	})
	t.Run("neither clock's offset changes anything", func(t *testing.T) {
		moved := &set{gwBase: -86_400_000_000_000, clientBaseMs: 3_600_000}
		for _, st := range stories {
			moved.add(st)
		}
		if got := moved.score(t, -1); got.Counts != want.Counts {
			t.Fatalf("got %+v, want %+v", got.Counts, want.Counts)
		}
	})
	t.Run("an id the gateway handled twice is unknown to the client's one row", func(t *testing.T) {
		r := &set{}
		r.add(stories[0])
		r.gateway = append(r.gateway, strings.ReplaceAll(strings.Join(r.gateway, "\n"), `"tenant":"t"`, `"tenant":"t","resendPhase":"x"`))
		res := r.score(t, -1)
		if len(res.Requests) != 1 || res.Requests[0].Why != WhySeveral || res.Counts[Completion].Unknown != 1 {
			t.Fatalf("got %+v, want one request, unknown for its two handlings", res.Requests)
		}
		// Without a client each handling is a stream the gateway counted.
		if c := scoreText(t, text(r.gateway), "", -1, true, false).Counts[Completion]; c.Good != 2 {
			t.Fatalf("got %+v from the gateway alone, want its two handlings", c)
		}
	})
	t.Run("two different rows for one slot are one unknown request", func(t *testing.T) {
		r := &set{}
		r.add(stories[0])
		r.client = append(r.client, strings.Replace(r.client[0], `"completed"`, `"stream_cut"`, 1))
		res := r.score(t, -1)
		if res.Why[WhyClientConflict] != 1 || res.Counts[Completion].Unknown != 2 {
			t.Fatalf("got %+v because %v, want the slot unknown and the handling it leaves unpaired counted, not believed", res.Counts[Completion], res.Why)
		}
	})
	t.Run("an id that a conflicting slot also names is not that of the other row either", func(t *testing.T) {
		r := &set{}
		r.add(stories[0])
		r.add(stories[0])
		// A third slot written twice, differently, and one of the two rows names the first request's id.
		r.client = append(r.client,
			`{"step":0,"seq":9,"status":200,"outcome":"completed","done":true,"attempts":1,"request_id":"req-0001"}`,
			`{"step":0,"seq":9,"status":200,"outcome":"stream_cut","done":false,"attempts":1,"request_id":"other"}`)
		res := r.score(t, -1)
		if c := res.Counts[Completion]; len(res.Requests) != 3 || c.Good != 1 || c.Unknown != 2 {
			t.Fatalf("got %+v over %d, want the second request good and both the slot and the first request unknown", c, len(res.Requests))
		}
	})
	t.Run("one id on two rows names neither", func(t *testing.T) {
		r := &set{}
		r.add(stories[0])
		r.client = append(r.client, strings.Replace(r.client[0], `"seq":1`, `"seq":2`, 1))
		res := r.score(t, -1)
		if len(res.Requests) != 2 || res.Counts[Completion].Unknown != 2 {
			t.Fatalf("got %+v, want two unknown requests and the handling counted with them, not a third time", res.Requests)
		}
	})
}

func TestMissingAndDamagedEvidence(t *testing.T) {
	s := &set{}
	s.add(stories[0])
	s.add(stories[0])
	gw, cl := text(s.gateway), text(s.client)

	t.Run("a torn last line of the gateway is dropped and the client's list still bounds the answer", func(t *testing.T) {
		res := scoreText(t, gw[:len(gw)-40], cl, 2, true, true)
		if len(res.Missing) != 0 || res.Counts[Completion].Good != 2 || res.Requests[1].Why != WhyClientOnly {
			t.Fatalf("got %+v missing %v, want two good, the second by the client's word alone", res.Requests, res.Missing)
		}
	})
	t.Run("a torn gateway file beside a client list with rows missing bounds nothing", func(t *testing.T) {
		// Every handling still in the file is paired, and the list does not say whose requests the lost end held.
		res := scoreText(t, gw[:len(gw)-40], cl, 3, true, true)
		if b := res.Budget(); len(res.Missing) != 1 || b.Objectives[Completion].Result != NoResult || b.State != StateUnknown {
			t.Fatalf("missing %v and completion %s, want NO RESULT", res.Missing, b.Objectives[Completion].Result)
		}
	})
	t.Run("a torn gateway file beside an empty client list bounds nothing", func(t *testing.T) {
		torn := strings.SplitAfter(gw, "\n")[0]
		res := scoreText(t, torn[:len(torn)-40], "", 0, true, true)
		if len(res.Missing) != 1 || res.Budget().State != StateUnknown {
			t.Fatalf("missing %v, want the torn file named as missing evidence", res.Missing)
		}
	})
	t.Run("a torn gateway file alone bounds nothing", func(t *testing.T) {
		res := scoreText(t, gw[:len(gw)-40], "", -1, true, false)
		b := res.Budget()
		if b.Objectives[Completion].LossLower != nil || b.Objectives[Completion].LossUpper != nil {
			t.Fatalf("bounds %v to %v, want none: a bound over what was read says nothing of what was lost", *b.Objectives[Completion].LossLower, *b.Objectives[Completion].LossUpper)
		}
		if len(res.Missing) != 1 || b.Objectives[Completion].Result != NoResult || b.State != StateUnknown {
			t.Fatalf("got %s with missing %v, want NO RESULT: nothing says how many requests the lost end held", b.Objectives[Completion].Result, res.Missing)
		}
	})
	t.Run("a torn client file with a meta is short by a known number", func(t *testing.T) {
		res := scoreText(t, gw, cl[:len(cl)-30], 2, true, true)
		if c := res.Counts[Completion]; len(res.Missing) != 0 || c.Good != 1 || c.Unknown != 2 {
			t.Fatalf("got %+v missing %v, want one good, the lost row and the handling it may have contradicted", c, res.Missing)
		}
	})
	t.Run("a torn client file without a meta bounds nothing", func(t *testing.T) {
		if res := scoreText(t, gw, cl[:len(cl)-30], -1, true, true); len(res.Missing) != 1 {
			t.Fatalf("missing %v, want a refusal", res.Missing)
		}
	})
	t.Run("an empty record set is not a perfect one", func(t *testing.T) {
		b := scoreText(t, "", "", 0, true, true).Budget()
		for _, o := range b.Objectives {
			if o.Result != NoResult || o.LossLower != nil || o.LossUpper != nil {
				t.Fatalf("%s is %s with bounds, want NO RESULT and none", o.Name, o.Result)
			}
		}
		if b.State != StateUnknown || !b.Freeze {
			t.Fatalf("state %s freeze %t, want unknown and frozen", b.State, b.Freeze)
		}
	})
	for name, bad := range map[string]string{
		"a damaged line in the middle": "{\"ev\":\"done\",\"requestId\"\n" + gw,
		"an event it does not know":    "{\"ev\":\"start\",\"requestId\":\"x\"}\n",
		"a line without an id":         "{\"ev\":\"done\"}\n",
	} {
		t.Run("the gateway reader refuses "+name, func(t *testing.T) {
			if err := (&GatewayRecords{}).Add("gateway", strings.NewReader(bad)); err == nil {
				t.Fatal("no error")
			}
		})
	}
	for name, bad := range map[string][2]string{
		"an outcome the client does not write": {`{"step":0,"seq":0,"outcome":"ok"}` + "\n", `{"rows_written":1}`},
		"a 429 under a status of 503":          {`{"step":0,"seq":0,"status":503,"outcome":"http_429"}` + "\n", `{"rows_written":1}`},
		"a completed answer without a status":  {`{"step":0,"seq":0,"status":0,"outcome":"completed","done":true}` + "\n", `{"rows_written":1}`},
		"no answer under a status":             {`{"step":0,"seq":0,"status":200,"outcome":"transport"}` + "\n", `{"rows_written":1}`},
		"a row without an outcome":             {`{"step":0,"seq":0}` + "\n", `{"rows_written":1}`},
		"a meta without the number of rows":    {cl, `{"rows_expected":2}`},
	} {
		t.Run("the client reader refuses "+name, func(t *testing.T) {
			if _, err := ReadClient("client", strings.NewReader(bad[0]), strings.NewReader(bad[1])); err == nil {
				t.Fatal("no error")
			}
		})
	}
}

func TestRecordsThatCannotBeRead(t *testing.T) {
	old := `{"ev":"arrive","requestId":"a","tenant":"t","arrivedUnixNanos":5}` + "\n" +
		`{"ev":"done","requestId":"a","status":200,"enteredUnixNanos":1,"endedUnixNanos":9}` + "\n"
	res := scoreText(t, old, "", -1, true, false)
	if len(res.Requests) != 1 || res.Requests[0].Why != WhyOldRecord || res.Counts[Completion].Unknown != 1 {
		t.Fatalf("got %+v, want a record of a gateway older than the stream fields kept as one unknown request", res.Requests)
	}

	// A record that cannot say how the request ended is a missing gateway end, and a client that saw the loss still establishes it.
	for name, gateway := range map[string]string{
		"arrive and done of an old gateway":    old,
		"a done line alone without an outcome": strings.SplitAfter(old, "\n")[1],
		"a new arrive and a done without one":  `{"ev":"arrive","requestId":"a","tenant":"t","arrivedUnixNanos":5,"stream":true}` + "\n" + strings.SplitAfter(old, "\n")[1],
	} {
		for row, want := range map[string][4]Verdict{
			`{"step":0,"seq":1,"status":200,"outcome":"stream_cut","done":false,"attempts":1,"request_id":"a"}`: {B, U, U, B},
			`{"step":0,"seq":1,"status":503,"outcome":"http_5xx","done":false,"attempts":1,"request_id":"a"}`:   {B, E, E, B},
		} {
			res = scoreText(t, gateway, row+"\n", 1, true, true)
			if len(res.Requests) != 1 || res.Requests[0].V != want || res.Requests[0].Why != WhyClientOnly {
				t.Errorf("%s with %s: got %+v, want %v by the client's word", name, row, res.Requests, want)
			}
		}
	}

	// So is a done line that says nothing a reader can use: one that contradicts itself, an outcome the gateway could not see, a name not known here.
	cut := &set{}
	cut.add(stories[1])
	for name, edit := range map[string][2]string{
		"a record that contradicts itself":     {`"streamEndedUnixNanos":`, `"streamEndedUnixNanos":99`},
		"an outcome the gateway could not see": {`"streamOutcome":"cut_after_content"`, `"streamOutcome":"unknown"`},
		"an outcome this reader does not know": {`"streamOutcome":"cut_after_content"`, `"streamOutcome":"a_later_name"`},
	} {
		silent := strings.Replace(cut.gateway[1], edit[0], edit[1], 1)
		if silent == cut.gateway[1] {
			t.Fatalf("%s: the edit changed nothing", name)
		}
		res = scoreText(t, cut.gateway[0]+"\n"+silent+"\n", text(cut.client), 1, true, true)
		if len(res.Requests) != 1 || res.Requests[0].V != [4]Verdict{B, U, U, B} || res.Requests[0].Why != WhyClientOnly {
			t.Errorf("%s: got %+v, want the cut the client saw", name, res.Requests)
		}
	}

	// One caller id used before and after the gateway learned to write the outcome.
	// The lines of the two gateways are told apart by their fields, so the old pair is one unknown and the later streams keep what was recorded.
	later := &set{}
	for range 3 {
		later.add(stories[0])
	}
	later.add(story{gw: "inflight"})
	same := old + text(later.gateway)
	for n := 1; n <= 4; n++ {
		same = strings.ReplaceAll(same, fmt.Sprintf(`"req-%04d"`, n), `"a"`)
	}
	res = scoreText(t, same, "", -1, true, false)
	if c := res.Counts[Completion]; len(res.Requests) != 5 || c.Good != 3 || c.Unknown != 2 || res.Why[WhyOldRecord] != 1 || res.Why[WhyInFlight] != 1 {
		t.Fatalf("got %+v because %v, want three good, the old pair unknown and the stream in flight unknown", c, res.Why)
	}
	// An old arrive line whose end was never written is one more unknown, and takes nothing from the later streams either.
	res = scoreText(t, `{"ev":"arrive","requestId":"a","tenant":"t","arrivedUnixNanos":6}`+"\n"+same, "", -1, true, false)
	if c := res.Counts[Completion]; len(res.Requests) != 6 || c.Good != 3 || res.Why[WhyOldRecord] != 2 {
		t.Fatalf("got %+v because %v, want three good and two old unknowns", c, res.Why)
	}

	// The same gateway killed with the request in flight: only the arrive line, and it does not say whether a stream was asked for.
	res = scoreText(t, strings.SplitAfter(old, "\n")[0], "", -1, true, false)
	if len(res.Requests) != 1 || res.Requests[0].Why != WhyOldRecord {
		t.Fatalf("got %+v, want an old arrive line without an end kept as one unknown request", res.Requests)
	}

	// A done line with no outcome at all was written by a gateway that could not say, even when its arrive line is not there to show it.
	alone := `{"ev":"done","requestId":"a","status":200,"enteredUnixNanos":1,"endedUnixNanos":9}` + "\n"
	res = scoreText(t, alone, "", -1, true, false)
	if len(res.Requests) != 1 || res.Requests[0].Why != WhyOldRecord {
		t.Fatalf("got %+v outside %v, want an old done line without its arrive line kept as one unknown request", res.Requests, res.Outside)
	}

	plain := `{"ev":"arrive","requestId":"a","tenant":"t","arrivedUnixNanos":5,"stream":false}` + "\n" +
		`{"ev":"done","requestId":"a","status":200,"enteredUnixNanos":1,"endedUnixNanos":9,"streamOutcome":"none"}` + "\n" +
		`{"ev":"done","requestId":"b","status":401,"enteredUnixNanos":1,"endedUnixNanos":9,"streamOutcome":"none"}` + "\n"
	res = scoreText(t, plain, "", -1, true, false)
	if len(res.Requests) != 0 || res.Outside["gateway requests that asked for no stream"] != 2 {
		t.Fatalf("got %+v outside %v, want no streaming request and two beside the objectives", res.Requests, res.Outside)
	}

	s := &set{}
	s.add(story{gw: "complete", waitMs: 300, trailMs: 10})
	backwards := strings.Replace(s.gateway[1], `"endedUnixNanos":`, `"endedUnixNanos":-`, 1)
	res = scoreText(t, s.gateway[0]+"\n"+backwards+"\n", "", -1, true, false)
	if res.Requests[0].Why != WhyBrokenRecord || res.Counts[Completion].Unknown != 1 {
		t.Fatalf("got %+v, want a line that ends before it starts believed in nothing", res.Requests)
	}

	// Each of these is a line no gateway writes, so none of its fields is believed.
	whole := s.gateway[1]
	for name, edit := range map[string][2]string{
		"complete under a status that is not 2xx":      {`"status":200`, `"status":503`},
		"last content after the handler returned":      {`"lastContentUnixNanos":`, `"lastContentUnixNanos":99`},
		"first content before the request entered":     {`"firstContentUnixNanos":`, `"firstContentUnixNanos":-`},
		"the stream's end after the handler's":         {`"streamEndedUnixNanos":`, `"streamEndedUnixNanos":99`},
		"a first content wait shorter than its stamps": {`"firstContentWaitNanos":300000000`, `"firstContentWaitNanos":100000000`},
		"first content after the last":                 {`"firstContentUnixNanos":`, `"firstContentUnixNanos":9`},
	} {
		broken := strings.Replace(whole, edit[0], edit[1], 1)
		if broken == whole {
			t.Fatalf("%s: the edit changed nothing", name)
		}
		res = scoreText(t, s.gateway[0]+"\n"+broken+"\n", "", -1, true, false)
		if res.Requests[0].Why != WhyBrokenRecord || res.Counts[GoodRequest].Unknown != 1 {
			t.Errorf("%s: got %+v, want it believed in nothing", name, res.Requests)
		}
	}
	// A last content stamped a moment after the stream's end and before the handler's is the race of two stamps and a wait of nothing.
	raced := strings.Replace(whole, `"streamEndedUnixNanos":320000000`, `"streamEndedUnixNanos":309000000`, 1)
	if raced == whole {
		t.Fatal("the edit changed nothing")
	}
	if res = scoreText(t, s.gateway[0]+"\n"+raced+"\n", "", -1, true, false); res.Requests[0].V != [4]Verdict{G, G, G, G} {
		t.Errorf("got %+v for a stream end stamped before the last content, want it good", res.Requests)
	}
	// First content that left only when the handler returned was timed by the record a little before the histogram timed it.
	atEnd := strings.Replace(whole, `"model":"m"`, `"model":"m","firstContentAtEnd":true`, 1)
	if res = scoreText(t, s.gateway[0]+"\n"+atEnd+"\n", "", -1, true, false); res.Requests[0].V[FirstContent] != U {
		t.Errorf("got %+v for first content stamped at the handler's end, want its first content unknown", res.Requests)
	}

	// A stream with content and no stamp of its last content or its end has a gap nobody measured.
	bare := strings.Replace(strings.Replace(s.gateway[1], `"lastContentUnixNanos"`, `"x"`, 1), `"firstContentWaitNanos"`, `"y"`, 1)
	res = scoreText(t, s.gateway[0]+"\n"+bare+"\n", "", -1, true, false)
	if got := res.Requests[0].V; got != [4]Verdict{G, U, U, U} {
		t.Fatalf("got %v, want complete with a first content and a gap that are unknown", got)
	}
}

// The ledger's sets are the rule file's sets, so the calculator and the alerts count the same streams as lost.
func TestTheOutcomeSetsAreTheRuleFiles(t *testing.T) {
	rules, err := os.ReadFile("../../config/prometheus/gateway_slo_rules.yaml")
	if err != nil {
		t.Fatal(err)
	}
	sets := regexp.MustCompile(`outcome=~"([a-z_|]+)"`).FindAllStringSubmatch(string(rules), 2)
	if len(sets) != 2 {
		t.Fatalf("found %d outcome sets in the first rule, want the lost set and the counted set", len(sets))
	}
	lost, counted := map[string]bool{}, map[string]bool{}
	for o := range strings.SplitSeq(sets[0][1], "|") {
		lost[o] = true
	}
	for o := range strings.SplitSeq(sets[1][1], "|") {
		counted[o] = true
	}
	if len(gatewayOutcomeClass) != 10 {
		t.Fatalf("%d outcomes, want the gateway's ten", len(gatewayOutcomeClass))
	}
	for o, class := range gatewayOutcomeClass {
		if (class == Bad) != lost[o] || (class == Good || class == Bad) != counted[o] {
			t.Errorf("%s is %s here, and the rules have it lost=%t counted=%t", o, class, lost[o], counted[o])
		}
	}
}

// A simple second opinion: every way the unknowns could have been, one at a time.
func enumerate(c Counts, targetPermille int) string {
	answer, _, _ := enumerateBounds(c, targetPermille)
	return answer
}

// enumerateBounds also returns the smallest and the largest loss any assignment gives, as bad over counted, or -1 when none counts anything.
func enumerateBounds(c Counts, targetPermille int) (answer string, lowest, highest float64) {
	lowest, highest = 2, -1
	met, missed := true, true
	var walk func(left, good, bad int)
	walk = func(left, good, bad int) {
		if left > 0 {
			walk(left-1, good+1, bad)
			walk(left-1, good, bad+1)
			walk(left-1, good, bad)
			return
		}
		if good+bad == 0 {
			met, missed = false, false
			return
		}
		within := bad*1000 <= (1000-targetPermille)*(good+bad)
		met, missed = met && within, missed && !within
		loss := float64(bad) / float64(good+bad)
		lowest, highest = min(lowest, loss), max(highest, loss)
	}
	walk(c.Unknown, c.Good, c.Bad)
	switch {
	case met:
		return Met, lowest, highest
	case missed:
		return Missed, lowest, highest
	}
	return NoResult, lowest, highest
}

func TestTheVerdictHoldsForEveryWayTheUnknownsCouldHaveBeen(t *testing.T) {
	r := rand.New(rand.NewSource(20261229))
	seen := map[string]int{}
	for range 4000 {
		c := Counts{Good: r.Intn(400), Bad: r.Intn(12), Excluded: r.Intn(5), Unknown: r.Intn(8)}
		if r.Intn(4) == 0 {
			c.Good = r.Intn(4)
		}
		for _, o := range Objectives {
			_, lowest, highest := enumerateBounds(c, o.TargetPermille)
			if lo, hi := bounds(c, false); (lo == nil) != (highest < 0) || lo != nil && (math.Abs(*lo-lowest) > 1e-12 || math.Abs(*hi-highest) > 1e-12) {
				t.Fatalf("%+v: bounds %v to %v, and enumerating the unknowns gives %v to %v", c, lo, hi, lowest, highest)
			}
			got, want := decide(c, o.TargetPermille, false), enumerate(c, o.TargetPermille)
			if got != want {
				t.Fatalf("%+v at %d: decided %s, and enumerating the unknowns gives %s", c, o.TargetPermille, got, want)
			}
			seen[got]++
		}
	}
	if seen[Met] < 100 || seen[Missed] < 100 || seen[NoResult] < 100 {
		t.Fatalf("the cases were %v, too few of one answer to compare", seen)
	}
	if got := decide(Counts{Bad: 100}, 990, true); got != NoResult {
		t.Fatalf("with evidence missing got %s, want NO RESULT however many losses were seen", got)
	}
	// Exactly on the budget is within it, and one more loss is not.
	if a, b := decide(Counts{Good: 99, Bad: 1}, 990, false), decide(Counts{Good: 98, Bad: 2}, 990, false); a != Met || b != Missed {
		t.Fatalf("1 of 100 is %s and 2 of 100 is %s, want MET and MISSED", a, b)
	}
}

// oracle says what a story's verdicts are from what happened, without reading a record.
func oracle(st story, demote bool) [numObjectives]Verdict {
	all := func(v Verdict) [numObjectives]Verdict { return [numObjectives]Verdict{v, v, v, v} }
	lost := map[string]bool{"cut_after_content": true, "cut_before_content": true, "engine_error": true, "failed": true}
	timing := func() (first, gap Verdict) {
		if st.waitMs == 0 {
			if st.gw == "client_left_late" {
				return B, E
			}
			return E, E
		}
		first, gap = G, G
		if st.waitMs > 1500 {
			first = B
		}
		if st.gapMs > 5000 || st.trailMs > 5000 {
			gap = B
		}
		return first, gap
	}
	finish := func(completion, first, gap Verdict) [numObjectives]Verdict {
		j := G
		switch {
		case completion == B || first == B || gap == B:
			j = B
		case completion == U || first == U || gap == U:
			j = U
		case completion == E:
			j = E
		}
		return [numObjectives]Verdict{completion, first, gap, j}
	}
	gwCompletion := E
	switch {
	case st.gw == "complete":
		gwCompletion = G
	case lost[st.gw]:
		gwCompletion = B
	}
	ended := st.gw != "" && st.gw != "inflight"
	if st.client == "" {
		if !ended || demote {
			return all(U)
		}
		first, gap := timing()
		return finish(gwCompletion, first, gap)
	}
	if st.client == "transport" {
		return all(U)
	}
	// What the client alone can say: 1 good, 2 bad, 3 excluded, 0 nothing.
	say := map[string]Verdict{"completed": G, "http_5xx": B, "http_429": E, "timeout": E, "cancelled": E}
	clientCompletion, decided := say[st.client]
	if st.client == "stream_cut" && !st.cDone {
		clientCompletion, decided = B, true
	}
	if !ended {
		if !decided {
			return all(U)
		}
		if st.cStatus != 0 && st.cStatus != 200 {
			return finish(clientCompletion, E, E)
		}
		return finish(clientCompletion, U, U)
	}
	if decided && clientCompletion != gwCompletion {
		return all(U)
	}
	first, gap := timing()
	return finish(gwCompletion, first, gap)
}

func TestRandomRecordSetsCountWhatHappened(t *testing.T) {
	clients := []struct {
		word   string
		done   bool
		status int
	}{{"", false, 0}, {"completed", true, 200}, {"stream_cut", false, 200}, {"stream_cut", true, 200}, {"http_5xx", false, 503},
		{"http_429", false, 429}, {"http_other", false, 404}, {"timeout", false, 200}, {"timeout", false, 0}, {"cancelled", false, 0}, {"transport", false, 0}}
	gateways := []string{"", "inflight", "complete", "cut_after_content", "cut_before_content", "engine_error", "failed", "refused", "caller_error", "client_left", "client_left_late"}
	waits := []int64{0, 1, 1499, 1500, 1501, 4000}
	gaps := []int64{0, 4999, 5000, 5001, 9000}
	verdicts := map[Verdict]int{}
	for seed := range int64(300) {
		r := rand.New(rand.NewSource(seed))
		s := &set{gwBase: r.Int63n(1e15), clientBaseMs: r.Int63n(1e9)}
		var all []story
		demote := false
		for range 1 + r.Intn(60) {
			c := clients[r.Intn(len(clients))]
			st := story{client: c.word, cDone: c.done, cStatus: c.status, gw: gateways[r.Intn(len(gateways))]}
			if st.client == "" && st.gw == "" {
				continue
			}
			noContent := map[string]bool{"cut_before_content": true, "failed": true, "refused": true, "caller_error": true, "client_left_late": true}
			if st.gw != "" && st.gw != "inflight" && !noContent[st.gw] {
				st.waitMs, st.gapMs, st.trailMs = waits[r.Intn(len(waits))], gaps[r.Intn(len(gaps))], gaps[r.Intn(len(gaps))]
			}
			// A row without an id cannot be paired, so its request is written as the two requests the ledger must see.
			if st.client == "transport" && r.Intn(2) == 0 {
				demote = true
				all = append(all, story{client: "transport", cNoID: true})
				if st.gw != "" {
					all = append(all, story{gw: st.gw, waitMs: st.waitMs, gapMs: st.gapMs, trailMs: st.trailMs})
				}
				continue
			}
			all = append(all, st)
		}
		// Rows the file lost: the client wrote them and they are gone.
		lostRows := 0
		if r.Intn(3) == 0 {
			lostRows = 1 + r.Intn(3)
			demote = true
		}
		var want [numObjectives]Counts
		tally := func(v [numObjectives]Verdict) {
			for o, verdict := range v {
				verdicts[verdict]++
				switch verdict {
				case G:
					want[o].Good++
				case B:
					want[o].Bad++
				case E:
					want[o].Excluded++
				default:
					want[o].Unknown++
				}
			}
		}
		for _, st := range all {
			s.add(st)
			tally(oracle(st, demote))
		}
		for range lostRows {
			tally([numObjectives]Verdict{U, U, U, U})
		}
		gw, cl := append([]string{}, s.gateway...), append([]string{}, s.client...)
		// Lines written twice, and in any order.
		for range r.Intn(5) {
			if len(gw) > 0 {
				gw = append(gw, gw[r.Intn(len(gw))])
			}
			if len(cl) > 0 {
				cl = append(cl, cl[r.Intn(len(cl))])
			}
		}
		r.Shuffle(len(gw), func(i, j int) { gw[i], gw[j] = gw[j], gw[i] })
		r.Shuffle(len(cl), func(i, j int) { cl[i], cl[j] = cl[j], cl[i] })
		res := scoreText(t, text(gw), text(cl), len(s.client)+lostRows, true, true)
		if res.Counts != want {
			t.Fatalf("seed %d: got %+v, want %+v", seed, res.Counts, want)
		}
		if len(res.Requests) != len(all)+lostRows {
			t.Fatalf("seed %d: %d requests in the ledger and %d happened", seed, len(res.Requests), len(all)+lostRows)
		}
		if _, err := ReadBudget(mustJSON(t, res.Budget())); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	}
	for _, v := range []Verdict{G, B, E, U} {
		if verdicts[v] < 500 {
			t.Fatalf("the random sets held %d verdicts of %s, too few to say they were compared", verdicts[v], v)
		}
	}
}
