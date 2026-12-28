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
	"slices"
	"strings"
	"testing"
	"time"
)

// TestGapsIn holds which counts show a loss.
//
// Mutations that turn a case red: count no hole inside a step, or none between two; miss a first line that came late; miss
// a process that went quiet; name one that said it ended; join two processes of one Pod.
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
		{"whole", []span{sp("a", 5, 9, 11, 20, 10), sp("a", 10, 595, 21, 500, 480)}, nil},
		{"started inside the time", []span{sp("a", 300, 595, 1, 500, 500)}, nil},
		{"a hole inside one step", []span{sp("a", 5, 595, 11, 20, 7)}, []LineGap{{"p", "a", at(5), at(595), 3}}},
		{"a hole between two steps", []span{sp("a", 5, 9, 11, 20, 10), sp("a", 60, 595, 121, 130, 10)}, []LineGap{{"p", "a", at(9), at(60), 100}}},
		{"the start is lost", []span{sp("a", 31, 595, 400, 500, 101)}, []LineGap{{"p", "a", time.Time{}, at(31), 0}}},
		{"it wrote before the time", []span{sp("a", 30, 595, 400, 500, 101)}, nil},
		{"it went quiet", []span{sp("a", 5, 569, 1, 20, 20)}, []LineGap{{"p", "a", at(569), time.Time{}, 0}}},
		{"it is between two marks", []span{sp("a", 5, 570, 1, 20, 20)}, nil},
		{"it ended and said so", []span{sp("a", 5, 9, 11, 20, 10), ended}, nil},
		{"the Pod's next process counts from one", []span{ended, sp("b", 40, 595, 1, 50, 50)}, nil},
		{"killed, and the Pod's next process lives", []span{sp("a", 5, 9, 11, 20, 10), sp("b", 40, 595, 1, 50, 50)}, []LineGap{{"p", "a", at(9), time.Time{}, 0}}},
	} {
		if got := gapsIn(c.spans, start, end); !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// TestInvestigateNamesLostLines holds that a span with lost gateway lines is in the report and takes "not charged" away.
//
// Mutations that turn a case red: do not ask for the counts; ask only for those around the request; leave a gap out of the
// evidence; say nothing when no line has a number; name a process that died long before; take a process that started within the
// time, and whose first lines are lost, for one that wrote before it.
func TestInvestigateNamesLostLines(t *testing.T) {
	const before, after = "2026-12-26T23:59:05Z", "00:00:58Z"
	whole := counted("gw-0", before, after, 100, 120, 21, 0)
	lived := counted("gw-0", "2026-12-26T00:00:00Z", "00:59:25Z", 1, 900, 9, 0)
	for _, c := range []struct {
		name, spans, lives string
		want               Verdict
		says               string
	}{
		{"nothing is lost", whole, lived, NotCharged, ""},
		{"a hole", counted("gw-0", before, after, 100, 120, 14, 0), lived, Unknown,
			`7 lines that gateway Pod "gw-0" wrote between 2026-12-26T23:59:05Z and 2026-12-27T00:00:58Z are not in the log store`},
		{"it went quiet for good", counted("gw-0", before, "00:00:01Z", 100, 120, 21, 0), counted("gw-0", before, "00:00:01Z", 1, 120, 9, 0), Unknown,
			`gateway Pod "gw-0" has no stored line after 2026-12-27T00:00:01Z and did not say that it ended`},
		{"it went quiet and came back", counted("gw-0", before, "00:00:01Z", 100, 120, 21, 0), lived, Unknown,
			`no line of gateway Pod "gw-0" is stored between 2026-12-27T00:00:01Z and 2026-12-27T00:01:02Z, although it ran then`},
		{"another replica has no line from then", whole, lived + counted("gw-1", "2026-12-26T00:00:00Z", "00:59:25Z", 1, 900, 9, 0), Unknown,
			`no line of gateway Pod "gw-1" is stored between 2026-12-26T23:59:00Z and 2026-12-27T00:01:02Z, although it ran then`},
		{"another replica went silent shortly before", whole, lived + counted("gw-1", "2026-12-26T00:00:00Z", "2026-12-26T23:40:00Z", 1, 900, 9, 0), Unknown,
			`gateway Pod "gw-1" has no stored line after 2026-12-26T23:40:00Z`},
		{"another replica died long before", whole, lived + counted("gw-1", "2026-12-26T00:00:00Z", "2026-12-26T20:00:00Z", 1, 900, 9, 0), NotCharged, ""},
		{"another replica ended shortly before", whole, lived + counted("gw-1", "2026-12-26T00:00:00Z", "2026-12-26T23:40:00Z", 1, 900, 9, 1), NotCharged, ""},
		{"its first lines are lost just after the time begins", counted("gw-0", "2026-12-26T23:59:10Z", after, 5, 120, 116, 0),
			counted("gw-0", "2026-12-26T23:59:20Z", "00:59:25Z", 6, 900, 9, 0), Unknown, `the lines that gateway Pod "gw-0" wrote before 2026-12-26T23:59:10Z are not in the log store`},
		{"it started just after the time begins", counted("gw-0", "2026-12-26T23:59:10Z", after, 1, 120, 120, 0),
			counted("gw-0", "2026-12-26T23:59:10Z", "00:59:25Z", 1, 900, 9, 0), NotCharged, ""},
		{"no line has a number", none, none, Unknown, "holds no numbered line of a gateway from that time"},
		{"a count that cannot be read", `{"pod":"gw-0"}`, lived, Unknown, "whether lines of a gateway were lost could not be read"},
	} {
		f := oneCut()
		f.spans, f.lives = c.spans, c.lives
		r := ask(f.serve(t), Ask{})
		if left := strings.Join(r.LeftOut, "\n"); r.Verdict != c.want || !strings.Contains(left, c.says) || (c.says == "") != (left == "") || !strings.Contains(r.Why, c.says) {
			t.Errorf("%s: %q because %q, left out %q", c.name, r.Verdict, r.Why, left)
		}
	}
	// A request that is nowhere may be among the lost lines, so then every gap in the store is named.
	f := fixture{usage: ledger("", ""), spans: counted("gw-0", "2026-12-24T00:00:00Z", "00:59:25Z", 1, 900, 880, 0)}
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
