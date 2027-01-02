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
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/gateway"
)

// LineGap is a span in which lines that a gateway process wrote are not in the log store, or may not be.
type LineGap struct {
	Pod, Writer string
	// From is the last stored line before the gap, and zero when none is stored before it.
	From time.Time
	// To is the first stored line after the gap, and zero when none is stored after it.
	To time.Time
	// Lines is how many are missing, and zero when nothing stored says how many.
	Lines int64
}

func (g LineGap) String() string {
	// A gap can begin or end within the same millisecond as a request, so the times are whole, as the store has them.
	at := func(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000000000Z07:00") }
	switch {
	case g.To.IsZero():
		return fmt.Sprintf("gateway Pod %q has no stored line after %s and did not say that it ended, so anything it wrote since is missing", g.Pod, at(g.From))
	case g.From.IsZero():
		return fmt.Sprintf("the lines that gateway Pod %q wrote before %s are not in the log store", g.Pod, at(g.To))
	case g.Lines == 0:
		return fmt.Sprintf("no line of gateway Pod %q is stored between %s and %s, although it ran then", g.Pod, at(g.From), at(g.To))
	default:
		return fmt.Sprintf("%d lines that gateway Pod %q wrote between %s and %s are not in the log store", g.Lines, g.Pod, at(g.From), at(g.To))
	}
}

const (
	// settle is how old a line is before it is missed, because batches reach the store late and out of order.
	settle = 30 * time.Second
	// quiet is how long a living gateway may seem silent; it writes a mark every gateway.LogMarkEvery.
	// So a time that is looked at is read this much further on both sides, and what lived has a line on each.
	quiet = 3 * gateway.LogMarkEvery
	// forgotten is how long before a request a gateway that went silent is still named.
	// One that died days ago cannot have handled it, and one still alive then has raised an alert.
	// It bounds in the same way how long after a request a gateway is named whose first lines are missing.
	forgotten = time.Hour
	// mostSpans bounds the rows of one question; an answer cut there would show gaps that are none.
	mostSpans = 50000
	mostNamed = 20
)

// span is what is stored of one gateway process within one step of time.
type span struct {
	pod, writer       string
	first, last, held int64
	since, until      time.Time
	closed            bool
}

// spans asks the store to count, so no line travels.
// A line stored twice counts once, because a collector that restarted reads its files again.
// It also returns the time by the store's clock, and zero when there is no span.
// One of the steps begins at edge, and so does every step before and after it; the zero time leaves them where the store puts them.
func (s Sources) spans(ctx context.Context, filter string, step time.Duration, edge time.Time) ([]span, time.Time, error) {
	// The store moves its steps back by the offset.
	var offset int64
	if !edge.IsZero() {
		offset = (int64(step) - edge.UnixNano()%int64(step)) % int64(step)
	}
	q := fmt.Sprintf("%s _time:>%s service:=%q namespace:=%q %s:* | stats by (_time:%dns offset %dns, pod, %s) min(%s) first, max(%s) last, "+
		"count_uniq(%s) held, min(_time) since, max(_time) until, count() if (_msg:=%q) closed | math now() as asked",
		filter, settle, "gateway", s.GatewayNamespace, gateway.LogWriter, int64(step), offset, gateway.LogWriter, gateway.LogLineNo, gateway.LogLineNo,
		gateway.LogLineNo, gateway.LogClosed)
	rows, err := s.rows(ctx, q, mostSpans)
	if err != nil {
		return nil, time.Time{}, err
	}
	if len(rows) >= mostSpans {
		return nil, time.Time{}, fmt.Errorf("the store holds over %d spans of gateway lines", mostSpans)
	}
	var out []span
	var asked time.Time
	for _, r := range rows {
		var bad error
		number := func(k string) int64 {
			n, err := strconv.ParseInt(r[k], 10, 64)
			bad = cmp.Or(bad, err)
			return n
		}
		at := func(k string) time.Time {
			t, err := time.Parse(time.RFC3339Nano, r[k])
			bad = cmp.Or(bad, err)
			return t
		}
		sp := span{pod: r["pod"], writer: r[gateway.LogWriter], first: number("first"), last: number("last"), held: number("held"),
			since: at("since"), until: at("until"), closed: number("closed") > 0}
		asked = time.Unix(0, number("asked"))
		if bad != nil {
			return nil, time.Time{}, fmt.Errorf("its count of gateway lines could not be read: %w", bad)
		}
		out = append(out, sp)
	}
	slices.SortFunc(out, inOrder)
	return out, asked, nil
}

// inOrder puts the spans of one process together, the oldest first.
func inOrder(a, b span) int {
	return cmp.Or(cmp.Compare(a.pod, b.pod), cmp.Compare(a.writer, b.writer), a.since.Compare(b.since))
}

// byProcess splits spans that are inOrder into one part for each.
func byProcess(all []span) [][]span {
	var out [][]span
	for _, sp := range all {
		if n := len(out); n > 0 && out[n-1][0].pod == sp.pod && out[n-1][0].writer == sp.writer {
			out[n-1] = append(out[n-1], sp)
		} else {
			out = append(out, []span{sp})
		}
	}
	return out
}

// gapsIn finds what is missing of each process between start and end.
//
// The spans must be read from quiet before start to quiet after end.
// Then a process that wrote before start is stored before it and one that went on is stored after end, so a hole at either
// edge lies between two numbers like any other, and there is no time near an edge in which a loss is let pass.
func gapsIn(spans []span, start, end time.Time) []LineGap {
	var out []LineGap
	for _, of := range byProcess(spans) {
		first, last, closed := of[0], of[0], false
		if first.first > 1 && !first.since.Before(start) {
			out = append(out, LineGap{Pod: first.pod, Writer: first.writer, To: first.since})
		}
		for i, sp := range of {
			if n := sp.first - last.last - 1; i > 0 && n > 0 {
				out = append(out, LineGap{sp.pod, sp.writer, last.until, sp.since, n})
			}
			if n := sp.last - sp.first + 1 - sp.held; n > 0 {
				out = append(out, LineGap{sp.pod, sp.writer, sp.since, sp.until, n})
			}
			last, closed = sp, closed || sp.closed
		}
		if !closed && last.until.Before(end) {
			out = append(out, LineGap{Pod: last.pod, Writer: last.writer, From: last.until})
		}
	}
	return out
}

// PodLines is what the log store holds of one gateway Pod's processes.
type PodLines struct {
	Newest time.Time
	Gaps   []LineGap
}

// RecentLines says, for each gateway Pod with a stored line in the last window, what is missing of it.
// A Pod whose lines never arrived is not in the answer, and only a source beside the store can name it.
func (s Sources) RecentLines(ctx context.Context, window time.Duration) (map[string]PodLines, error) {
	spans, asked, err := s.spans(ctx, "_time:"+window.String(), gateway.LogMarkEvery, time.Time{})
	if err != nil {
		return nil, err
	}
	out := map[string]PodLines{}
	for _, sp := range spans {
		p := out[sp.pod]
		if sp.until.After(p.Newest) {
			p.Newest = sp.until
		}
		out[sp.pod] = p
	}
	for _, g := range gapsIn(spans, asked.Add(quiet-window), asked.Add(-settle-quiet)) {
		p := out[g.Pod]
		p.Gaps = append(p.Gaps, g)
		out[g.Pod] = p
	}
	return out, nil
}

// lost names the spans around the request in which gateway lines are missing.
//
// Every replica counts, because any of them can have handled the same request ID once more.
// With no time known the whole store is searched, as every line of the request may be among the lost ones.
func (s Sources) lost(ctx context.Context, from, to time.Time, r *Report) {
	unread := func(err error) {
		r.LeftOut = append(r.LeftOut, "whether lines of a gateway were lost could not be read: "+err.Error())
	}
	filter, step := "_time:7d", 10*time.Minute
	var start, end time.Time
	if !from.IsZero() {
		filter = window(from.Add(-quiet), to.Add(quiet))
		step, start, end = stepsAround(from, to)
	}
	began := time.Now()
	spans, asked, err := s.spans(ctx, filter, step, start)
	if err != nil {
		unread(err)
		return
	}
	var gaps []LineGap
	if from.IsZero() {
		gaps = gapsIn(spans, asked.AddDate(0, 0, -7).Add(quiet), asked.Add(-settle-quiet))
	} else {
		about := func(g LineGap) bool { return !g.From.After(end) && !g.To.Before(start) }
		// A process with no line in all that time shows only in what it wrote before and after.
		lives, again, err := s.spans(ctx, "_time:7d "+lifecycle, wholeLife, time.Time{})
		if err != nil {
			unread(err)
			return
		}
		// The first answer lacks what was written after its own time, so the time of the later one would call a loss what was only not asked for, and let pass what was not seen.
		// An answer without a line gives no time, and then it was asked no earlier than the later one less all that passed since.
		if asked.IsZero() && !again.IsZero() {
			asked = again.Add(-time.Since(began))
		}
		judged := end
		if latest := asked.Add(-settle - quiet); latest.Before(judged) {
			judged = latest
		}
		// Without a line there is no time, and the report says below that nothing is stored.
		if judged.Before(to) && !asked.IsZero() {
			r.LeftOut = append(r.LeftOut, fmt.Sprintf("whether the last lines a gateway wrote after %s were lost cannot be said yet", judged.UTC().Format(time.RFC3339)))
		}
		// The spans reach beyond the time that was asked about, and a hole that is whole on either side of it is no loss from then.
		// One without an end or a beginning may reach into it and stays.
		for _, g := range gapsIn(spans, start, judged) {
			if g.From.IsZero() || g.To.IsZero() || about(g) {
				gaps = append(gaps, g)
			}
		}
		silent := silentOver(lives, spans, gaps, start, judged)
		// Only the first of them are written out, and each may cost questions of its own.
		all := slices.Concat(lives, spans)
		for i := range gaps[:min(len(gaps), mostNamed)] {
			if err := s.reach(ctx, &gaps[i], all, gaps[i].From, gaps[i].To); err != nil {
				unread(err)
				return
			}
		}
		for i := range silent[:min(len(silent), max(0, mostNamed-len(gaps)))] {
			// One that is silent over all that time is stored on both sides of it, and the nearest lines there are its ends.
			from, to := silent[i].From, silent[i].To
			if !from.IsZero() && !to.IsZero() {
				from, to = time.Time{}, time.Time{}
			}
			if err := s.reach(ctx, &silent[i], all, from, to); err != nil {
				unread(err)
				return
			}
		}
		gaps = append(gaps, silent...)
	}
	// What a process wrote only before or after the time says nothing about whether lines from within it are kept.
	kept := slices.ContainsFunc(spans, func(sp span) bool {
		return from.IsZero() || !sp.since.After(to.Add(around)) && !sp.until.Before(from.Add(-around))
	})
	if !kept && len(gaps) == 0 {
		r.LeftOut = append(r.LeftOut, "the log store holds no numbered line of a gateway from that time, so lost lines would not show")
	}
	for _, g := range gaps[:min(len(gaps), mostNamed)] {
		r.LeftOut = append(r.LeftOut, g.String())
	}
	if n := len(gaps) - mostNamed; n > 0 {
		r.LeftOut = append(r.LeftOut, fmt.Sprintf("%d more spans of lost gateway lines are not listed", n))
	}
}

// lifecycle selects the lines a gateway writes of itself, of which one is due every gateway.LogMarkEvery.
var lifecycle = fmt.Sprintf("_msg:in(%q, %q, %q)", gateway.LogOpened, gateway.LogMark, gateway.LogClosed)

// wholeLife is a step that is longer than any time a question reaches over.
const wholeLife = 8 * 24 * time.Hour

// reach moves an end of the gap that is not known, which is zero in from or to, to the nearest line of its process that is stored beyond it.
//
// The time that was looked at bounds what was read and not what is missing, and a line outside it says more of the gap than its edge.
// An end beyond which all has no line stays as it is, because there the process may have begun or stopped.
func (s Sources) reach(ctx context.Context, g *LineGap, all []span, from, to time.Time) error {
	known := *g
	for _, l := range all {
		if l.pod != known.Pod || l.writer != known.Writer {
			continue
		}
		var err error
		// A gap without a beginning is looked at from its end, and one that is silent over all the time from where that begins.
		if before := cmp.Or(known.From, known.To); from.IsZero() && l.since.Before(before) {
			if g.From, err = s.lastBefore(ctx, known, l.since, before); err != nil {
				return err
			}
			from = g.From
		}
		if after := cmp.Or(known.To, known.From); to.IsZero() && l.until.After(after) {
			if g.To, err = s.firstAfter(ctx, known, after, l.until); err != nil {
				return err
			}
			to = g.To
		}
	}
	return nil
}

// lastBefore is the time of the last line of the gap's process that is stored before the given time; one is known from oldest.
//
// The lines a gateway writes of itself are few, so the last of them is looked for first, and all lines only from there on.
func (s Sources) lastBefore(ctx context.Context, g LineGap, oldest, before time.Time) (time.Time, error) {
	near := oldest
	for _, of := range []string{lifecycle, ""} {
		got, err := s.extent(ctx, g, of, "[", near, before, ")")
		if err != nil {
			return time.Time{}, err
		}
		if got.until.After(near) {
			near = got.until
		}
	}
	return near, nil
}

// firstAfter is the time of the first line of the gap's process that is stored after the given time; one is known from newest.
func (s Sources) firstAfter(ctx context.Context, g LineGap, after, newest time.Time) (time.Time, error) {
	near := newest
	for _, of := range []string{lifecycle, ""} {
		got, err := s.extent(ctx, g, of, "(", after, near, "]")
		if err != nil {
			return time.Time{}, err
		}
		if !got.since.IsZero() && got.since.Before(near) {
			near = got.since
		}
	}
	return near, nil
}

// extent is the first and the last stored line of the gap's process between two times, and the zero span when there is none.
// open and shut are the store's brackets, which say whether each of the times is part of it.
func (s Sources) extent(ctx context.Context, g LineGap, of, open string, from, to time.Time, shut string) (span, error) {
	filter := fmt.Sprintf("_time:%s%s, %s%s pod:=%q %s:=%q %s", open, from.UTC().Format(time.RFC3339Nano), to.UTC().Format(time.RFC3339Nano), shut,
		g.Pod, gateway.LogWriter, g.Writer, of)
	// The steps are counted from 1970 and one can end inside the time, which leaves two spans.
	got, _, err := s.spans(ctx, filter, wholeLife, time.Time{})
	if err != nil || len(got) == 0 {
		return span{}, err
	}
	return span{since: got[0].since, until: got[len(got)-1].until}, nil
}

// stepsAround divides the time around a request into at most 100 steps, none shorter than a mark is due.
//
// That time is a whole number of steps, so no step holds lines from both sides of an end of it.
// A hole in such a step could not be placed, and one from outside the time would count as a loss within it.
// A step is a whole number of nanoseconds, so the time ends up to 100 of them later than asked.
func stepsAround(from, to time.Time) (step time.Duration, start, end time.Time) {
	start = from.Add(-around)
	length := to.Add(around).Sub(start)
	n := max(1, min(100, length/gateway.LogMarkEvery))
	step = (length + n - 1) / n
	return step, start, start.Add(n * step)
}

// silentOver finds the processes that lived, or may have lived, between start and end and have no stored line from then.
// Each of lives covers a process as a whole, so its numbers say nothing about a gap.
// A start, mark or end can be lost like any other line, so a process is taken to have lived from its first line in either of them to its last.
//
// The spans reach beyond that time, so a process can have lines on both sides of it and consecutive numbers.
// It writes a mark every gateway.LogMarkEvery all the same, so its silence is a gap; named holds the ones that are found already.
func silentOver(lives, spans []span, named []LineGap, start, end time.Time) []LineGap {
	var out []LineGap
	all := slices.Concat(lives, spans)
	slices.SortFunc(all, inOrder)
	for _, of := range byProcess(all) {
		first, last := of[0], slices.MaxFunc(of, func(a, b span) int { return a.until.Compare(b.until) })
		closed := slices.ContainsFunc(of, func(l span) bool { return l.closed })
		its := func(sp span) bool { return sp.writer == last.writer && sp.pod == last.pod }
		within := func(sp span) bool { return its(sp) && !sp.since.After(end) && !sp.until.Before(start) }
		known := slices.ContainsFunc(named, func(g LineGap) bool { return g.Writer == last.writer && g.Pod == last.pod })
		switch {
		case slices.ContainsFunc(spans, within), slices.ContainsFunc(spans, its) && (known || end.Sub(start) < quiet):
		case first.since.Before(start) && last.until.After(end):
			out = append(out, LineGap{Pod: last.pod, Writer: last.writer, From: start, To: end})
		case !closed && last.until.Before(start) && last.until.After(start.Add(-forgotten)):
			out = append(out, LineGap{Pod: last.pod, Writer: last.writer, From: last.until})
		case first.first > 1 && first.since.After(end) && first.since.Before(end.Add(forgotten)):
			// It began before its first stored line, and nothing says that this was after the time.
			out = append(out, LineGap{Pod: first.pod, Writer: first.writer, To: first.since})
		}
	}
	return out
}
