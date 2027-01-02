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
package incident

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/gateway"
)

// TestGapsIn holds which counts show a loss.
//
// Mutations that turn a case red: count no hole inside a step, or none between two; allow a first or a last line within the
// time as if it lay beyond it; miss a process that went quiet; name one that said it ended; join two processes of one Pod.
func TestGapsIn(t *testing.T) {
	start := time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)
	at := func(s int) time.Time { return start.Add(time.Duration(s) * time.Second) }
	end := at(600)
	sp := func(writer string, since, until int, first, last, held int64) span {
		return span{pod: "p", writer: writer, first: first, last: last, held: held, since: at(since), until: at(until)}
	}
	ended := sp("a", 20, 30, 21, 30, 10)
	ended.closed = true
	for _, c := range []struct {
		name  string
		spans []span
		want  []LineGap
	}{
		{"nothing stored", nil, nil},
		{"whole", []span{sp("a", -5, 9, 11, 20, 10), sp("a", 10, 605, 21, 500, 480)}, nil},
		{"started inside the time", []span{sp("a", 300, 605, 1, 500, 500)}, nil},
		{"a hole inside one step", []span{sp("a", -5, 605, 11, 20, 7)}, []LineGap{{"p", "a", at(-5), at(605), 3}}},
		{"a hole between two steps", []span{sp("a", -5, 9, 11, 20, 10), sp("a", 60, 605, 121, 130, 10)}, []LineGap{{"p", "a", at(9), at(60), 100}}},
		{"a hole just after the start", []span{sp("a", -5, -5, 100, 100, 1), sp("a", 10, 605, 104, 500, 397)}, []LineGap{{"p", "a", at(-5), at(10), 3}}},
		{"a hole just before the end", []span{sp("a", -5, 595, 11, 20, 10), sp("a", 605, 605, 24, 24, 1)}, []LineGap{{"p", "a", at(595), at(605), 3}}},
		{"nothing from before the start", []span{sp("a", 0, 605, 400, 500, 101)}, []LineGap{{"p", "a", time.Time{}, at(0), 0}}},
		{"its first line lies before the start", []span{sp("a", -1, 605, 400, 500, 101)}, nil},
		{"nothing from after the end", []span{sp("a", -5, 599, 1, 20, 20)}, []LineGap{{"p", "a", at(599), time.Time{}, 0}}},
		{"its last line lies at the end", []span{sp("a", -5, 600, 1, 20, 20)}, nil},
		{"it ended and said so", []span{sp("a", -5, 9, 11, 20, 10), ended}, nil},
		{"the Pod's next process counts from one", []span{sp("a", -5, 9, 11, 20, 10), ended, sp("b", 40, 605, 1, 50, 50)}, nil},
		{"killed, and the Pod's next process lives", []span{sp("a", -5, 9, 11, 20, 10), sp("b", 40, 605, 1, 50, 50)}, []LineGap{{"p", "a", at(9), time.Time{}, 0}}},
	} {
		if got := gapsIn(c.spans, start, end); !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// askedAt is the store's clock in what counted returns.
var askedAt = fmt.Sprint(time.Date(2026, 12, 27, 1, 0, 0, 0, time.UTC).UnixNano())

// TestInvestigateNamesLostLines holds that a span with lost gateway lines is in the report and takes "not charged" away.
//
// Mutations that turn a case red: do not ask for the counts; ask only for those around the request; leave a gap out of the
// evidence; say nothing when no line has a number; name a process that died long before or is first stored long after; read no
// further than the time that is looked at, on either side; say nothing of a request that is too young to judge.
// Two gaps within one second are told apart only by a time that keeps its fraction.
func TestALineGapKeepsItsWholeTimes(t *testing.T) {
	from := time.Date(2026, 12, 27, 0, 0, 1, 987_654_321, time.UTC)
	got := LineGap{Pod: "gw-0", From: from, To: from.Add(20 * time.Millisecond), Lines: 3}.String()
	if want := "between 2026-12-27T00:00:01.987654321Z and 2026-12-27T00:00:02.007654321Z"; !strings.Contains(got, want) {
		t.Errorf("the gap reads %q, want %q in it", got, want)
	}
}

func TestInvestigateNamesLostLines(t *testing.T) {
	const before, after = "2026-12-26T23:58:55Z", "00:01:08Z"
	whole := counted("gw-0", before, after, 100, 120, 21, 0)
	lived := counted("gw-0", "2026-12-26T00:00:00Z", "00:59:25Z", 1, 900, 9, 0)
	for _, c := range []struct {
		name, spans, lives string
		want               Verdict
		says               string
	}{
		{"nothing is lost", whole, lived, NotCharged, ""},
		{"a hole", counted("gw-0", before, after, 100, 120, 14, 0), lived, Unknown,
			`7 lines that gateway Pod "gw-0" wrote between 2026-12-26T23:58:55.000000000Z and 2026-12-27T00:01:08.000000000Z are not in the log store`},
		{"it went quiet for good", counted("gw-0", before, "00:00:01Z", 100, 120, 21, 0), counted("gw-0", before, "00:00:01Z", 1, 120, 9, 0), Unknown,
			`gateway Pod "gw-0" has no stored line after 2026-12-27T00:00:01.000000000Z and did not say that it ended`},
		{"it went quiet and came back", counted("gw-0", before, "00:00:01Z", 100, 120, 21, 0), lived, Unknown,
			`no line of gateway Pod "gw-0" is stored between 2026-12-27T00:00:01.000000000Z and 2026-12-27T00:59:25.000000000Z, although it ran then`},
		{"another replica has no line from then", whole, lived + counted("gw-1", "2026-12-26T00:00:00Z", "00:59:25Z", 1, 900, 9, 0), Unknown,
			`no line of gateway Pod "gw-1" is stored between 2026-12-26T00:00:00.000000000Z and 2026-12-27T00:59:25.000000000Z, although it ran then`},
		{"another replica wrote nothing in all that time and its numbers go on", whole + counted("gw-1", "2026-12-26T23:58:40Z", "2026-12-26T23:58:50Z", 8, 9, 2, 0) +
			counted("gw-1", "00:01:12Z", "00:01:12Z", 10, 10, 1, 1), lived + counted("gw-1", "2026-12-26T00:00:00Z", "00:01:12Z", 1, 10, 9, 1), Unknown,
			`no line of gateway Pod "gw-1" is stored between 2026-12-26T23:58:50.000000000Z and 2026-12-27T00:01:12.000000000Z, although it ran then`},
		{"another replica has only request lines, from before and after, and its numbers go on", whole + counted("gw-1", "2026-12-26T23:58:40Z", "2026-12-26T23:58:50Z", 8, 9, 2, 0) +
			counted("gw-1", "00:01:12Z", "00:01:12Z", 10, 10, 1, 0), lived, Unknown,
			`no line of gateway Pod "gw-1" is stored between 2026-12-26T23:58:50.000000000Z and 2026-12-27T00:01:12.000000000Z, although it ran then`},
		{"another replica has its start from long ago too, and its numbers go on", whole + counted("gw-1", "2026-12-26T23:58:40Z", "2026-12-26T23:58:50Z", 8, 9, 2, 0) +
			counted("gw-1", "00:01:12Z", "00:01:12Z", 10, 10, 1, 0), lived + counted("gw-1", "2026-12-26T00:00:00Z", "2026-12-26T00:00:00Z", 1, 1, 1, 0), Unknown,
			`no line of gateway Pod "gw-1" is stored between 2026-12-26T23:58:50.000000000Z and 2026-12-27T00:01:12.000000000Z, although it ran then`},
		{"another replica went silent shortly before", whole, lived + counted("gw-1", "2026-12-26T00:00:00Z", "2026-12-26T23:40:00Z", 1, 900, 9, 0), Unknown,
			`gateway Pod "gw-1" has no stored line after 2026-12-26T23:40:00.000000000Z`},
		{"another replica died long before", whole, lived + counted("gw-1", "2026-12-26T00:00:00Z", "2026-12-26T20:00:00Z", 1, 900, 9, 0), NotCharged, ""},
		{"another replica ended shortly before", whole, lived + counted("gw-1", "2026-12-26T00:00:00Z", "2026-12-26T23:40:00Z", 1, 900, 9, 1), NotCharged, ""},
		{"its first lines are lost just after the time begins", counted("gw-0", "2026-12-26T23:59:10Z", after, 5, 120, 116, 0),
			counted("gw-0", "2026-12-26T23:59:20.000000000Z", "00:59:25Z", 6, 900, 9, 0), Unknown, `the lines that gateway Pod "gw-0" wrote before 2026-12-26T23:59:10.000000000Z are not in the log store`},
		{"it started just after the time begins", counted("gw-0", "2026-12-26T23:59:10Z", after, 1, 120, 120, 0),
			counted("gw-0", "2026-12-26T23:59:10Z", "00:59:25Z", 1, 900, 9, 0), NotCharged, ""},
		{"lines are lost between a mark from before the time and one just after it begins",
			counted("gw-0", before, before, 100, 100, 1, 0) + counted("gw-0", "2026-12-26T23:59:10Z", after, 104, 120, 17, 0), lived, Unknown,
			`3 lines that gateway Pod "gw-0" wrote between 2026-12-26T23:58:55.000000000Z and 2026-12-26T23:59:10.000000000Z are not in the log store`},
		{"it lived long before, and nothing is stored from around the beginning", counted("gw-0", "2026-12-26T23:59:10Z", after, 104, 120, 17, 0), lived, Unknown,
			`no line of gateway Pod "gw-0" is stored between 2026-12-26T00:00:00.000000000Z and 2026-12-26T23:59:10.000000000Z, although it ran then`},
		{"lines are lost before the time by a replica that ended before it", whole +
			counted("gw-1", "2026-12-26T23:58:35Z", "2026-12-26T23:58:45Z", 80, 90, 6, 1), lived + counted("gw-1", "2026-12-26T00:00:00Z", "2026-12-26T23:58:45Z", 1, 90, 9, 1), NotCharged, ""},
		{"lines are lost after the time", whole + counted("gw-0", "00:01:20Z", "00:01:30Z", 121, 140, 10, 0), lived, NotCharged, ""},
		{"lines are lost over the end of the time", counted("gw-0", before, "00:00:50Z", 100, 119, 20, 0) + counted("gw-0", "00:01:20Z", "00:01:30Z", 124, 140, 17, 0), lived, Unknown,
			`4 lines that gateway Pod "gw-0" wrote between 2026-12-27T00:00:50.000000000Z and 2026-12-27T00:01:20.000000000Z are not in the log store`},
		{"another replica is stored only from after the time, and not from its first line", whole,
			lived + counted("gw-1", "00:20:00Z", "00:59:25Z", 40, 900, 9, 0), Unknown, `the lines that gateway Pod "gw-1" wrote before 2026-12-27T00:20:00.000000000Z are not in the log store`},
		{"another replica started after the time", whole, lived + counted("gw-1", "00:20:00Z", "00:59:25Z", 1, 900, 9, 0), NotCharged, ""},
		{"another replica is stored only from long after the time", whole, lived + counted("gw-1", "02:20:00Z", "02:59:25Z", 40, 900, 9, 0), NotCharged, ""},
		{"no line has a number", none, none, Unknown, "holds no numbered line of a gateway from that time"},
		{"no opening, mark or end is stored at all", whole, none, NotCharged, ""},
		{"a gateway wrote its first line only after the time", counted("gw-0", "00:01:20Z", "00:01:30Z", 1, 3, 3, 0), none, Unknown, "holds no numbered line of a gateway from that time"},
		{"a gateway ended before the time", counted("gw-0", "2026-12-26T23:58:35Z", "2026-12-26T23:58:45Z", 80, 85, 6, 1), none, Unknown, "holds no numbered line of a gateway from that time"},
		{"a count that cannot be read", `{"pod":"gw-0"}`, lived, Unknown, "whether lines of a gateway were lost could not be read"},
	} {
		f := oneCut()
		f.spans, f.lives = c.spans, c.lives
		r := ask(f.serve(t), Ask{})
		if left := strings.Join(r.LeftOut, "\n"); r.Verdict != c.want || !strings.Contains(left, c.says) || (c.says == "") != (left == "") || !strings.Contains(r.Why, c.says) {
			t.Errorf("%s: %q because %q, left out %q", c.name, r.Verdict, r.Why, left)
		}
	}
	// A gap ends at the nearest lines that are stored, also where those are outside the time that was read.
	// The nearest one can be a request's, which is looked for only from the nearest line that the gateway writes of itself.
	mark := func(at string) string { return counted("gw-0", at, at, 1, 1, 1, 0) }
	for _, c := range []struct{ name, spans, near, says string }{
		{"the first line in reach comes after the time", counted("gw-0", "00:01:12Z", "00:01:30Z", 104, 120, 17, 0),
			mark("2026-12-26T23:57:00.000Z") + mark("2026-12-26T23:58:20.000Z") + mark("00:01:20Z"), "between 2026-12-26T23:58:20.000000000Z and 2026-12-27T00:01:12.000000000Z"},
		{"the end is silent", counted("gw-0", before, "00:00:01Z", 100, 120, 21, 0), mark("00:03:10Z") + mark("00:02:20Z") + mark("2026-12-26T23:59:55Z"),
			"between 2026-12-27T00:00:01.000000000Z and 2026-12-27T00:02:20.000000000Z"},
		{"nothing is in reach", counted("gw-9", before, after, 1, 9, 9, 0), mark("2026-12-26T23:50:00Z") + mark("00:09:00Z"),
			"between 2026-12-26T23:50:00.000000000Z and 2026-12-27T00:09:00.000000000Z"},
	} {
		f := oneCut()
		f.spans, f.lives, f.near = c.spans, lived, c.near
		if r := ask(f.serve(t), Ask{}); !strings.Contains(strings.Join(r.LeftOut, "\n"), `no line of gateway Pod "gw-0" is stored `+c.says+", although it ran then") {
			t.Errorf("%s: left out %q, want %q", c.name, r.LeftOut, c.says)
		}
	}
	// The last lines of a gateway can be missed only once a later one was due.
	f := oneCut()
	f.spans = strings.ReplaceAll(counted("gw-0", before, "00:00:03Z", 100, 120, 21, 0), askedAt, fmt.Sprint(time.Date(2026, 12, 27, 0, 0, 40, 0, time.UTC).UnixNano()))
	f.lives = strings.ReplaceAll(lived, askedAt, fmt.Sprint(time.Date(2026, 12, 27, 0, 0, 40, 0, time.UTC).UnixNano()))
	if r := ask(f.serve(t), Ask{}); r.Verdict != Unknown || len(r.LeftOut) != 1 || !strings.Contains(r.LeftOut[0], "after 2026-12-26T23:59:40Z were lost cannot be said yet") {
		t.Errorf("asked too early: %q, left out %q", r.Verdict, r.LeftOut)
	}
	// The later question does not make up for what the first one could not see yet.
	at := func(body string, clock time.Time) string {
		return strings.ReplaceAll(body, askedAt, fmt.Sprint(clock.UnixNano()))
	}
	early := time.Date(2026, 12, 27, 0, 0, 57, 0, time.UTC)
	f.spans, f.lives = at(counted("gw-0", before, "00:00:50Z", 100, 119, 20, 0), early), at(lived, early.Add(time.Hour))
	if r := ask(f.serve(t), Ask{}); r.Verdict != Unknown || len(r.LeftOut) != 1 || !strings.Contains(r.LeftOut[0], "after 2026-12-26T23:59:57Z were lost cannot be said yet") {
		t.Errorf("the first question came too early: %q, left out %q", r.Verdict, r.LeftOut)
	}
	// Without a line around the request the first answer has no time, and the later one's is close to it.
	f.spans, f.lives = none, at(lived, early)
	if r := ask(f.serve(t), Ask{}); r.Verdict != Unknown || !strings.Contains(strings.Join(r.LeftOut, "\n"), "cannot be said yet") {
		t.Errorf("the first question found no line: %q, left out %q", r.Verdict, r.LeftOut)
	}
	// A store without any line gives no time, and none is made up for it.
	f.spans, f.lives = none, none
	if r := ask(f.serve(t), Ask{}); len(r.LeftOut) != 1 || !strings.Contains(r.LeftOut[0], "holds no numbered line") {
		t.Errorf("nothing is stored: left out %q", r.LeftOut)
	}
	// A request that is nowhere may be among the lost lines, so then every gap in the store is named.
	f = fixture{usage: ledger("", ""), spans: counted("gw-0", "2026-12-24T00:00:00Z", "00:59:25Z", 1, 900, 880, 0)}
	if r := ask(f.serve(t), Ask{}); len(r.LeftOut) != 1 || !strings.Contains(r.LeftOut[0], "20 lines that gateway Pod") {
		t.Errorf("nothing found: left out %q", r.LeftOut)
	}
	// A list that never ends would hide the verdict.
	f.spans = ""
	for range mostNamed + 3 {
		f.spans += counted("gw-0", "00:59:00Z", "00:59:25Z", 1, 900, 880, 0)
	}
	if r := ask(f.serve(t), Ask{}); len(r.LeftOut) != mostNamed+1 || !strings.Contains(r.LeftOut[mostNamed], "more spans of lost gateway lines are not listed") {
		t.Errorf("many gaps: %d left out, the last %q", len(r.LeftOut), r.LeftOut[len(r.LeftOut)-1])
	}
}

// The process's last line is the latest of all it has, and not one of the span that began last.
//
// Mutation that turns this red: take the span that began last for the one that ended last.
func TestSilentOverTakesTheLatestLine(t *testing.T) {
	start := time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)
	end := start.Add(2 * time.Minute)
	at := func(since, until time.Time) []span {
		return []span{{pod: "gw-0", writer: "w", first: 1, since: since, until: until}}
	}
	got := silentOver(at(start.Add(-time.Hour), end.Add(time.Hour)), at(start.Add(-20*time.Second), start.Add(-10*time.Second)), nil, start, end)
	if want := (LineGap{Pod: "gw-0", Writer: "w", From: start, To: end}); len(got) != 1 || got[0] != want {
		t.Errorf("got %v, want %v", got, want)
	}
}

// A step that held lines from both sides of an end of the time would give a loss from outside it to the request.
//
// Mutations that turn this red: leave the steps where the store puts them; move them the other way; make them whole seconds.
func TestLostSplitsTheStepsAtTheTimeAskedAbout(t *testing.T) {
	for _, length := range []time.Duration{0, 7 * time.Second, time.Millisecond, 13*time.Second + 251*time.Millisecond, 47 * time.Minute} {
		from := time.Date(2026, 12, 27, 0, 0, 3, 123456789, time.UTC)
		to := from.Add(length)
		var step, offset int64
		s := stores(t)
		s.Client = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			if _, by, ok := strings.Cut(r.URL.Query().Get("query"), "stats by (_time:"); ok && step == 0 {
				if _, err := fmt.Sscanf(by, "%dns offset %dns", &step, &offset); err != nil {
					t.Errorf("the steps of %q: %v", by, err)
				}
			}
			return http.DefaultTransport.RoundTrip(r)
		})}
		s.lost(context.Background(), from, to, &Report{})
		if step < int64(gateway.LogMarkEvery) {
			t.Fatalf("%s: a step of %d ns", length, step)
		}
		// The store begins its steps at the multiples of the step less the offset, which was read from one.
		asked, start, end := stepsAround(from, to)
		if asked != time.Duration(step) || !start.Equal(from.Add(-around)) || end.Before(to.Add(around)) || end.Sub(to.Add(around)) > 100 {
			t.Errorf("%s: steps of %d ns, and %s from %s to %s", length, step, asked, start, end)
		}
		for _, edge := range []time.Time{start, end} {
			if off := (edge.UnixNano() + offset) % step; off != 0 {
				t.Errorf("%s: a step begins %d ns before %s", length, off, edge)
			}
		}
	}
}

// Mutation that turns this red: give a gap to another Pod, or leave a Pod without one out.
func TestRecentLines(t *testing.T) {
	f := fixture{spans: counted("gw-0", "00:50:05Z", "00:59:25Z", 100, 199, 90, 0) + counted("gw-1", "00:50:05Z", "00:59:28Z", 1, 10, 10, 0)}
	got, err := f.serve(t).RecentLines(context.Background(), 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if a, b := got["gw-0"], got["gw-1"]; len(got) != 2 || len(a.Gaps) != 1 || a.Gaps[0].Lines != 10 || len(b.Gaps) != 0 || b.Newest.Second() != 28 {
		t.Errorf("got %+v", got)
	}
	f.spans = strings.Repeat(counted("gw-0", "00:50:05Z", "00:59:25Z", 1, 2, 2, 0), mostSpans)
	if _, err := f.serve(t).RecentLines(context.Background(), time.Minute); err == nil {
		t.Error("an answer that was cut is taken for a whole one")
	}
}
