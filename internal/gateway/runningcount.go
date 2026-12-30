package gateway

import (
	"encoding/json"
	"slices"
	"strings"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// runningCountOption is vLLM's stream option for a token count on every chunk.
// It is not part of the OpenAI API, so an engine that was not shown to accept it is never sent it: Triton's frontend
// answers 422 to a field it does not know.
const runningCountOption = "continuous_usage_stats"

// runningCountImages are the engine images a recorded exchange covers (testdata/vllm-wire).
// A new release is added here with a capture of its own, because the shape of a chunk is what the caller's stream is
// restored from.
var runningCountImages = []string{platformv1.VLLMV0271Digest}

// engineCountsWhileRunning reports whether the engine serving d can be asked for a token count on every chunk.
//
// The controller has to report its rendered vLLM engine in force, for the reason enginePriorityScheduled gives: during
// a rollout the Pods that answer may be another engine's.
func engineCountsWhileRunning(d *platformv1.InferenceDeployment) bool {
	return enginePriorityScheduled(d) && slices.ContainsFunc(runningCountImages, func(digest string) bool {
		return strings.HasSuffix(d.Spec.Image, "@"+digest)
	})
}

// allCountWhileRunning reports whether every backend a request may reach can be asked; false for none.
// One body is sent to whichever of them answers, so a fallback that might refuse the field keeps it out of the first
// attempt too.
func allCountWhileRunning(targets []*BackendRef) bool {
	return len(targets) > 0 && !slices.ContainsFunc(targets, func(t *BackendRef) bool { return !t.CountsWhileRunning })
}

// setsOption reports whether the caller turned a stream option on.
// A value that is not a boolean is the engine's to read or refuse, so it counts as set.
func setsOption(raw json.RawMessage) bool {
	switch string(raw) {
	case "", jsonNull, "false":
		return false
	}
	return true
}

// usageMember is the name of the member a running count comes in.
const usageMember = "usage"

// countFilter takes the running count out of one event of a stream: the member "usage" of the chunk's outer object,
// when its value is an object.
//
// It works on the bytes as they came and never writes JSON of its own, so what is left is what the engine would have
// sent without the count: the same key order, number spelling, spacing and line ends.
// It takes an event in pieces of any size and holds only a comma, a name and the space around them, so an event too
// large to hold is filtered as well.
type countFilter struct {
	out []byte

	// The line the filter is in.
	line   lineKind
	prefix []byte
	// afterCR is set when the last line ended in a CR, whose LF may still come.
	afterCR bool
	// brk is the end of a data line that fell inside a piece not yet kept or dropped.
	// Whether it goes with the piece is known only when the next line shows what it is.
	brk []byte

	// The JSON text of the event, which its data lines carry between them.
	at      jsonPlace
	depth   int
	quoted  bool
	escaped bool
	name    []byte
	// first is true while no member of the outer object has been kept, so there is no comma before the next one.
	first bool

	piece pieceState
	// raw is the undecided piece as it came, and rest what stays of it when it is dropped.
	raw, rest []byte
}

type lineKind int

const (
	lineUnread lineKind = iota
	// lineColon is a data line of which only the name and the colon are read.
	lineColon
	lineData
	lineOther
)

// jsonPlace is where in the outer object the next byte falls.
type jsonPlace int

const (
	placeStart jsonPlace = iota
	placeName
	placeInName
	placeColon
	placeValue
	placeInValue
	// placeAfterFirst follows a dropped first member, whose comma comes after it and not before.
	placeAfterFirst
	// placeDone is past the object, or in data that is not one, such as [DONE].
	placeDone
)

type pieceState int

const (
	pieceNone pieceState = iota
	pieceHeld
	pieceDropped
)

// write filters the next bytes of the event and returns what can be passed on.
// The result is valid until the next call.
func (f *countFilter) write(b []byte) []byte {
	f.out = f.out[:0]
	for _, c := range b {
		f.byte(c)
	}
	return f.out
}

// end returns what is still held and makes the filter ready for the next event.
func (f *countFilter) end() []byte {
	f.out = f.out[:0]
	switch f.line {
	case lineUnread:
		f.other()
	case lineColon:
		f.startData()
	}
	f.keep()
	*f = countFilter{out: f.out, prefix: f.prefix[:0], brk: f.brk[:0], name: f.name[:0], raw: f.raw[:0], rest: f.rest[:0], afterCR: f.afterCR}
	return f.out
}

func (f *countFilter) byte(c byte) {
	if c == '\n' && f.afterCR {
		// The second half of a CRLF belongs to the line before.
		f.afterCR = false
		f.lineBreak(c)
		return
	}
	f.afterCR = c == '\r'
	if f.line == lineColon {
		// One space after the colon is part of the prefix and not of the data.
		if c == ' ' {
			f.prefix = append(f.prefix, c)
		}
		f.startData()
		if c == ' ' {
			return
		}
	}
	if c == '\r' || c == '\n' {
		if f.line == lineUnread {
			f.other()
		}
		f.lineBreak(c)
		f.line = lineUnread
		return
	}
	switch f.line {
	case lineUnread:
		f.prefix = append(f.prefix, c)
		if !strings.HasPrefix(dataPrefix, string(f.prefix)) {
			f.other()
		} else if len(f.prefix) == len(dataPrefix) {
			f.line = lineColon
		}
	case lineOther:
		f.pass([]byte{c}, []byte{c})
	default:
		f.json(c)
	}
}

// lineBreak handles one byte of a line end.
func (f *countFilter) lineBreak(c byte) {
	if len(f.brk) > 0 || (f.piece != pieceNone && f.line == lineData) {
		f.brk = append(f.brk, c)
		f.boundHeld()
		return
	}
	f.pass([]byte{c}, []byte{c})
}

// startData passes the prefix of a data line, once it is whole.
func (f *countFilter) startData() {
	f.line = lineData
	if len(f.brk) > 0 {
		// Two data lines with nothing between them are one text, so the break inside a piece goes where the piece goes.
		f.pass(append(f.brk, f.prefix...), nil)
	} else {
		f.pass(f.prefix, f.prefix)
	}
	f.brk, f.prefix = f.brk[:0], f.prefix[:0]
}

// other settles the current line as one that carries no data, and passes what was read of it.
// Such a line stays whatever becomes of the piece around it, and so does the break before it.
func (f *countFilter) other() {
	f.line = lineOther
	b := append(f.brk, f.prefix...)
	f.pass(b, b)
	f.brk, f.prefix = f.brk[:0], f.prefix[:0]
}

// pass sends bytes to where the current piece goes: raw when it is kept, and rest when it is dropped.
func (f *countFilter) pass(raw, rest []byte) {
	switch f.piece {
	case pieceNone:
		f.out = append(f.out, raw...)
	case pieceHeld:
		f.raw, f.rest = append(f.raw, raw...), append(f.rest, rest...)
		f.boundHeld()
	case pieceDropped:
		f.out = append(f.out, rest...)
	}
}

// maxHeldBytes bounds the text held while it is not known whether a member is the running count.
// An engine puts a comma, a name and a colon there, and one that sent spaces or comments without end would otherwise grow the gateway.
const maxHeldBytes = 4 << 10

// boundHeld keeps a piece that is still undecided once it is that long, so whatever member follows it is passed on as it came.
func (f *countFilter) boundHeld() {
	if len(f.raw)+len(f.brk) > maxHeldBytes {
		f.keep()
	}
}

// hold begins a piece that is kept or dropped once more of it is read.
func (f *countFilter) hold() { f.piece = pieceHeld }

func (f *countFilter) keep() {
	if f.piece == pieceHeld {
		f.out = append(f.out, f.raw...)
	}
	f.piece, f.raw, f.rest = pieceNone, f.raw[:0], f.rest[:0]
}

func (f *countFilter) drop() {
	f.out = append(f.out, f.rest...)
	f.piece, f.raw, f.rest = pieceDropped, f.raw[:0], f.rest[:0]
}

// json follows one byte of the event's JSON text.
func (f *countFilter) json(c byte) {
	space := c == ' ' || c == '\t'
	switch f.at {
	case placeStart:
		if !space {
			f.at, f.first = placeDone, true
			if c == '{' {
				f.at = placeName
			}
		}
	case placeName:
		switch {
		case space:
		case c == '"':
			if f.first {
				// The space before the first name stays, and the comma after its value goes with it.
				f.keep()
				f.hold()
			}
			f.at, f.name = placeInName, f.name[:0]
		default:
			f.keep()
			f.at = placeDone
		}
	case placeInName:
		switch {
		case f.escaped:
			f.escaped = false
		case c == '\\':
			f.escaped = true
		case c == '"':
			f.at = placeColon
		}
		if f.at == placeInName {
			// No spelling of the name is longer than an escape of six bytes for each letter, so one byte past that settles it.
			if len(f.name) <= 6*len(usageMember) {
				f.name = append(f.name, c)
			}
			if len(f.name) > 6*len(usageMember) {
				f.keep()
			}
		}
	case placeColon:
		if !space {
			f.at = placeValue
		}
	case placeValue:
		if space {
			break
		}
		if c == '{' && f.piece == pieceHeld && f.isUsage() {
			f.drop()
		} else {
			f.keep()
		}
		f.at, f.depth = placeInValue, 0
		f.value(c)
		return
	case placeInValue:
		f.value(c)
		return
	case placeAfterFirst:
		switch {
		case space:
		case c == ',':
			f.drop()
			f.at = placeName
		default:
			f.keep()
			f.at = placeDone
		}
	}
	f.pass([]byte{c}, nil)
}

// isUsage reports whether the name just read is usageMember, however it is spelled.
func (f *countFilter) isUsage() bool {
	// The name is kept as it was written, up to the quote that ends it, so quotes around it make it a JSON string again.
	quoted := append(append([]byte{'"'}, f.name...), '"')
	var name string
	return json.Unmarshal(quoted, &name) == nil && name == usageMember
}

// value follows one byte of a member's value, and finds the byte that ends it.
func (f *countFilter) value(c byte) {
	if f.quoted {
		switch {
		case f.escaped:
			f.escaped = false
		case c == '\\':
			f.escaped = true
		case c == '"':
			f.quoted = false
		}
		f.pass([]byte{c}, nil)
		return
	}
	if f.depth == 0 && (c == ',' || c == '}') {
		if c == ',' {
			// The comma belongs to the member it introduces.
			f.at, f.first = placeName, false
			f.hold()
		} else {
			f.at = placeDone
		}
		f.pass([]byte{c}, nil)
		return
	}
	switch c {
	case '"':
		f.quoted = true
	case '{', '[':
		f.depth++
	case '}', ']':
		f.depth--
	}
	f.pass([]byte{c}, nil)
	if f.piece == pieceDropped && f.depth == 0 {
		// The object that was the count has closed.
		f.piece = pieceNone
		if f.first {
			f.at = placeAfterFirst
			f.hold()
		}
	}
}
