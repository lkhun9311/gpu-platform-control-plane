package gateway

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// throughWriter sends a stream through a strip writer in pieces whose sizes next gives.
func throughWriter(t *testing.T, w *usageStripWriter, in string, next func() int) string {
	t.Helper()
	rr := httptest.NewRecorder()
	w.ResponseWriter = rr
	for i := 0; i < len(in); {
		end := min(i+next(), len(in))
		if n, err := w.Write([]byte(in[i:end])); err != nil || n != end-i {
			t.Fatalf("write %q: %d, %v", in[i:end], n, err)
		}
		i = end
	}
	if err := w.end(); err != nil {
		t.Fatal(err)
	}
	return rr.Body.String()
}

// The cases a chunk can put a count in, each beside the bytes the same chunk has without it.
// Mutations that turn this red: take out a nested usage, take out a usage of null, or leave the comma behind.
func TestCountFilterTakesOutOnlyTheRunningCount(t *testing.T) {
	const count = `{"prompt_tokens":3,"total_tokens":4,"completion_tokens":1}`
	const choices = `"choices":[{"index":0,"delta":{"content":"x"}}]`
	for name, c := range map[string]struct{ in, want string }{
		"last member":              {`data: {"id":"a",` + choices + `,"usage":` + count + "}\n\n", `data: {"id":"a",` + choices + "}\n\n"},
		"middle member":            {`data: {` + choices + `,"usage":` + count + `,"z":1.50}` + "\n\n", `data: {` + choices + `,"z":1.50}` + "\n\n"},
		"first member":             {`data: {"usage":` + count + `,` + choices + "}\n\n", `data: {` + choices + "}\n\n"},
		"first with spaces":        {`data: { "usage" : ` + count + ` , ` + choices + " }\n\n", `data: { ` + choices + " }\n\n"},
		"spaces around":            {`data: {` + choices + ` , "usage" : ` + count + ` , "z": 1}` + "\n\n", `data: {` + choices + `  , "z": 1}` + "\n\n"},
		"null stays":               {`data: {` + choices + `,"usage":null}` + "\n\n", `data: {` + choices + `,"usage":null}` + "\n\n"},
		"in the text":              {`data: {"choices":[{"delta":{"content":",\"usage\":{\"a\":1}"}}]}` + "\n\n", `data: {"choices":[{"delta":{"content":",\"usage\":{\"a\":1}"}}]}` + "\n\n"},
		"nested":                   {`data: {"choices":[{"delta":{"content":"x"},"usage":{"a":1}}],"m":{"usage":{"b":2}}}` + "\n\n", `data: {"choices":[{"delta":{"content":"x"},"usage":{"a":1}}],"m":{"usage":{"b":2}}}` + "\n\n"},
		"escaped name":             {`data: {` + choices + `,"\u0075sage":` + count + `,"usage":` + count + "}\n\n", `data: {` + choices + "}\n\n"},
		"no space after the colon": {`data:{` + choices + `,"usage":` + count + "}\n\n", `data:{` + choices + "}\n\n"},
		"over several lines": {"data: {" + choices + ",\ndata: \"usage\": {\ndata: \"prompt_tokens\": 3, \"completion_tokens\": 1}\ndata: }\n\n",
			"data: {" + choices + "\ndata: }\n\n"},
		"other fields stay": {"event: m\ndata: {" + choices + ",\nid: 7\ndata: \"usage\":" + count + "}\nretry: 5\n\n",
			"event: m\ndata: {" + choices + "\nid: 7\ndata: }\nretry: 5\n\n"},
		"a braces count": {`data: {` + choices + `,"usage":{"s":"}\"{","n":{"o":[1,{}]}},"z":2}` + "\n\n", `data: {` + choices + `,"z":2}` + "\n\n"},
		"cut inside":     {`data: {` + choices + `,"usage":{"prompt_tok`, `data: {` + choices},
		"cut before":     {`data: {` + choices + `,"usa`, `data: {` + choices + `,"usa`},
		"not JSON":       {"data: [DONE], \"usage\":{}\n\n", "data: [DONE], \"usage\":{}\n\n"},
	} {
		for _, nl := range []string{"\n", "\r\n", "\r"} {
			in, want := strings.ReplaceAll(c.in, "\n", nl), strings.ReplaceAll(c.want, "\n", nl)
			for _, step := range []int{1, 2, 5, 1 << 20} {
				if got := throughWriter(t, &usageStripWriter{running: true}, in, func() int { return step }); got != want {
					t.Errorf("%s, line end %q, step %d:\ngot  %q\nwant %q", name, nl, step, got, want)
				}
			}
		}
	}
}

// streamPair writes one random stream twice at once: as an engine sends it with running counts and without them.
//
// The second text is the test's oracle.
// It is never derived from the first: each byte is added to both, and a count to the first alone.
type streamPair struct {
	r             *rand.Rand
	nl            string
	with, without strings.Builder
	// lines is true for an event whose data is split over lines.
	lines bool
}

func (p *streamPair) both(s string) { p.with.WriteString(s); p.without.WriteString(s) }

// gap is what may stand between two JSON tokens: nothing, a space, or the next data line.
func (p *streamPair) gap() string {
	switch n := p.r.IntN(8); {
	case n == 0:
		return " "
	case n == 1 && p.lines:
		return p.nl + "data: "
	}
	return ""
}

func (p *streamPair) str() string {
	words := []string{`usage`, `"usage":{"prompt_tokens":1}`, `,"usage":{`, `}`, `]`, `\`, "data: ", "\n\n", "한글", "é", "<&>", "[DONE]", "x"}
	var b strings.Builder
	for range p.r.IntN(5) {
		b.WriteString(words[p.r.IntN(len(words))])
	}
	if p.r.IntN(200) == 0 {
		b.WriteString(strings.Repeat("y", maxHeldEvent+p.r.IntN(100)))
	}
	out, _ := json.Marshal(b.String())
	return string(out)
}

func (p *streamPair) value(depth int) string {
	n := p.r.IntN(7)
	if depth == 0 {
		n = p.r.IntN(5)
	}
	switch n {
	case 0:
		return []string{"1", "-0.50", "1e3", "12345678901234567890"}[p.r.IntN(4)]
	case 1:
		return []string{"true", "false", jsonNull}[p.r.IntN(3)]
	case 2, 3, 4:
		return p.str()
	case 5:
		var v []string
		for range p.r.IntN(4) {
			v = append(v, p.gap()+p.value(depth-1)+p.gap())
		}
		return "[" + strings.Join(v, ",") + "]"
	}
	var v []string
	for range p.r.IntN(4) {
		name := p.str()
		if p.r.IntN(3) == 0 {
			name = `"usage"`
		}
		v = append(v, p.gap()+name+p.gap()+":"+p.gap()+p.value(depth-1)+p.gap())
	}
	return "{" + strings.Join(v, ",") + "}"
}

// chunk writes a content chunk, with a count at a random place among its members.
func (p *streamPair) chunk() {
	p.lines = p.r.IntN(3) == 0
	if p.r.IntN(6) == 0 {
		p.both([]string{": usage", "event: usage", "id: 1", "data"}[p.r.IntN(3)] + p.nl)
	}
	p.both("data:" + []string{" ", ""}[p.r.IntN(2)] + "{" + []string{"", " "}[p.r.IntN(2)])
	members := []string{`"choices"` + p.gap() + `:[{"index":0,"delta":` + p.value(2) + `}]`}
	for range p.r.IntN(4) {
		members = append(members, fmt.Sprintf(`"m%d":%s%s`, p.r.IntN(100), p.gap(), p.value(2)))
	}
	if p.r.IntN(5) == 0 {
		members = append(members, `"usage":null`)
	}
	p.r.Shuffle(len(members), func(i, j int) { members[i], members[j] = members[j], members[i] })
	at := -1
	if p.r.IntN(5) > 0 {
		at = p.r.IntN(len(members) + 1)
	}
	count := `"usage"` + p.gap() + ":" + p.gap() + `{"prompt_tokens":` + p.gap() + `7,"completion_tokens":2,"d":` + p.value(1) + p.gap() + `}`
	for i, m := range members {
		if i == at && i == 0 {
			p.with.WriteString(count + p.gap() + "," + p.gap())
		}
		if i > 0 {
			if i == at {
				p.with.WriteString("," + p.gap() + count)
			}
			p.both("," + p.gap())
		}
		p.both(m)
		if i < len(members)-1 {
			p.both(p.gap())
		}
	}
	if at == len(members) {
		p.with.WriteString("," + p.gap() + count)
	}
	p.both(p.gap() + "}" + p.nl + p.nl)
}

// A member name that never ends must not be kept whole, or an engine that sends one grows the gateway without limit.
// Mutation that turns this red: append every byte of the name.
func TestCountFilterKeepsABoundedName(t *testing.T) {
	var f countFilter
	in := `data: {"` + strings.Repeat("a", 1<<16)
	out := len(f.write([]byte(in)))
	if len(f.name) > 6*len(usageMember)+1 || cap(f.raw) > 1<<10 {
		t.Fatalf("a name of %d bytes left %d bytes of name and %d of held text", 1<<16, len(f.name), cap(f.raw))
	}
	if out != len(in) {
		t.Fatalf("%d of %d bytes were passed on", out, len(in))
	}
}

// Text between two members that never ends must be passed on too.
// The count after it then reaches the client, which is the price of the bound.
// Mutation that turns this red: drop the call of boundHeld from pass.
func TestCountFilterBoundsWhatItHoldsBetweenMembers(t *testing.T) {
	const tail = `"usage":{"prompt_tokens":3}}` + "\n\n"
	for name, filler := range map[string]string{
		"spaces":   strings.Repeat(" ", 1<<16),
		"comments": "\n" + strings.Repeat(": still here\n", 1<<12) + "data: ",
		"lines":    strings.Repeat("\ndata: ", 1<<13),
	} {
		var f countFilter
		in := `data: {"id":1,` + filler + tail
		var out []byte
		held := 0
		for i := range len(in) {
			out = append(out, f.write([]byte(in[i:i+1]))...)
			held = max(held, len(f.raw)+len(f.rest)+len(f.brk))
		}
		out = append(out, f.end()...)
		if held > 2*maxHeldBytes+64 {
			t.Errorf("%s: %d bytes were held", name, held)
		}
		if string(out) != in {
			t.Errorf("%s: %d bytes came out of %d", name, len(out), len(in))
		}
	}
}

// Random streams, line ends and read sizes, against the text the engine would have sent without the counts.
// Mutations that turn this red: any of those named above, forget the state of a string between two reads, or pass an
// event too large to hold without filtering it.
func TestCountFilterAgainstTheStreamWithoutCounts(t *testing.T) {
	const usageChunk = `data: {"choices":[],"usage":{"prompt_tokens":7,"completion_tokens":9}}`
	large := 0
	for seed := range uint64(4000) {
		r := rand.New(rand.NewPCG(seed, 1204))
		p := &streamPair{r: r, nl: []string{"\n", "\r\n", "\r"}[r.IntN(3)]}
		keepFinal := r.IntN(2) == 0
		for range 1 + r.IntN(6) {
			before := p.with.Len()
			p.chunk()
			if p.with.Len()-before > maxHeldEvent {
				large++
			}
		}
		p.with.WriteString(usageChunk + p.nl + p.nl)
		if keepFinal {
			p.without.WriteString(usageChunk + p.nl + p.nl)
		}
		p.both("data: [DONE]" + p.nl + p.nl)
		most := []int{1, 9, 300, 70000}[r.IntN(4)]
		if p.with.Len() > maxHeldEvent {
			most = 70000
		}
		got := throughWriter(t, &usageStripWriter{running: true, keepFinal: keepFinal}, p.with.String(), func() int { return 1 + r.IntN(most) })
		if want := p.without.String(); got != want {
			i := 0
			for i < min(len(got), len(want)) && got[i] == want[i] {
				i++
			}
			t.Fatalf("seed %d: first difference at %d:\ngot  %.300q\nwant %.300q", seed, i, got[max(0, i-60):], want[max(0, i-60):])
		}
	}
	if large == 0 {
		t.Fatal("no event was too large to hold, so that path was not tried")
	}
}

// What the gateway asks the engine for and what it then takes out of the stream, for each thing a caller can say.
// Mutations that turn this red: send the option to an engine not known to accept it, override a caller's own value, or
// strip the counts of a caller who asked for both.
func TestRequestUsageAsksForRunningCounts(t *testing.T) {
	const both = `{"continuous_usage_stats":true,"include_usage":true}`
	const final = `{"include_usage":true}`
	for _, c := range []struct {
		options         string
		accepts         bool
		sent            string
		strip, stripRun bool
	}{
		{``, true, both, true, true},
		{`{}`, true, both, true, true},
		{`null`, true, both, true, true},
		{`{"include_usage":false}`, true, both, true, true},
		{`{"include_usage":true}`, true, both, false, true},
		{`{"include_usage":true,"continuous_usage_stats":false}`, true, both, false, true},
		{`{"include_usage":true,"continuous_usage_stats":null}`, true, both, false, true},
		{`{"include_usage":true,"continuous_usage_stats":true}`, true, both, false, false},
		// Without include_usage vLLM sends no count at all, so the caller of this one must see none.
		{`{"continuous_usage_stats":true}`, true, both, true, true},
		{`{"continuous_usage_stats":true}`, false, both, true, true},
		// vLLM reads 1 as true, so this caller asked for both.
		{`{"include_usage":1,"continuous_usage_stats":true}`, true, both, true, false},
		// Not a boolean, so the engine reads or refuses it as it would without the gateway.
		{`{"include_usage":true,"continuous_usage_stats":"no"}`, true, `{"continuous_usage_stats":"no","include_usage":true}`, false, false},
		{``, false, final, true, false},
		{`{"include_usage":true}`, false, final, false, false},
		{`{"include_usage":true,"continuous_usage_stats":true}`, false, both, false, false},
		{`{"include_usage":true,"continuous_usage_stats":false}`, false, `{"continuous_usage_stats":false,"include_usage":true}`, false, false},
		{`7`, true, `7`, false, false},
	} {
		body := `{"model":"m","stream":true}`
		if c.options != "" {
			body = `{"model":"m","stream":true,"stream_options":` + c.options + `}`
		}
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		get, meta, err := readRequestMeta(r, false)
		if err != nil {
			t.Fatal(err)
		}
		r.GetBody = get
		u := &usageTrace{}
		if err := u.requestUsage(r, meta, c.accepts); err != nil {
			t.Fatal(err)
		}
		var sent struct {
			StreamOptions json.RawMessage `json:"stream_options"`
		}
		if err := json.NewDecoder(r.Body).Decode(&sent); err != nil {
			t.Fatal(err)
		}
		if string(sent.StreamOptions) != c.sent || u.strip != c.strip || u.stripRunning != c.stripRun {
			t.Errorf("options %q, accepted %v: sent %s, strip %v, strip running %v; want %s, %v, %v",
				c.options, c.accepts, sent.StreamOptions, u.strip, u.stripRunning, c.sent, c.strip, c.stripRun)
		}
	}
}

// Only a vLLM engine of a recorded image, reported in force for this generation, is asked.
// Mutations that turn this red: drop the image, the engine kind or the condition from engineCountsWhileRunning, or let
// one accepting backend decide for all.
func TestOnlyARecordedEngineIsAskedForRunningCounts(t *testing.T) {
	engine := func(image string, e *platformv1.InferenceEngine, observed int64, status metav1.ConditionStatus) *platformv1.InferenceDeployment {
		d := &platformv1.InferenceDeployment{}
		d.Generation = 3
		d.Spec.Image, d.Spec.Engine = image, e
		d.Status.Conditions = []metav1.Condition{{Type: platformv1.ConditionEngineInForce, Status: status, ObservedGeneration: observed}}
		return d
	}
	vllm := &platformv1.InferenceEngine{VLLM: &platformv1.VLLMEngine{}}
	for name, c := range map[string]struct {
		d    *platformv1.InferenceDeployment
		want bool
	}{
		"recorded":              {engine(platformv1.VLLMV0271Image, vllm, 3, metav1.ConditionTrue), true},
		"a mirror of it":        {engine("mirror.example/vllm@"+platformv1.VLLMV0271Digest, vllm, 3, metav1.ConditionTrue), true},
		"another release":       {engine(platformv1.VLLMV0320Image, vllm, 3, metav1.ConditionTrue), false},
		"a tag":                 {engine("vllm/vllm-openai:v0.27.1", vllm, 3, metav1.ConditionTrue), false},
		"Triton":                {engine(platformv1.TritonV2610Image, &platformv1.InferenceEngine{Triton: &platformv1.TritonEngine{}}, 3, metav1.ConditionTrue), false},
		"rolling out":           {engine(platformv1.VLLMV0271Image, vllm, 3, metav1.ConditionFalse), false},
		"an older generation":   {engine(platformv1.VLLMV0271Image, vllm, 2, metav1.ConditionTrue), false},
		"not rendered, only so": {engine(platformv1.VLLMV0271Image, nil, 3, metav1.ConditionTrue), false},
	} {
		if got := backendRefOf(c.d).CountsWhileRunning; got != c.want {
			t.Errorf("%s: got %v, want %v", name, got, c.want)
		}
	}
	yes, no := &BackendRef{CountsWhileRunning: true}, &BackendRef{}
	for _, c := range []struct {
		targets []*BackendRef
		want    bool
	}{{nil, false}, {[]*BackendRef{yes}, true}, {[]*BackendRef{yes, yes}, true}, {[]*BackendRef{yes, no}, false}, {[]*BackendRef{no, yes}, false}} {
		if got := allCountWhileRunning(c.targets); got != c.want {
			t.Errorf("%d targets: got %v, want %v", len(c.targets), got, c.want)
		}
	}
	if reflect.DeepEqual(*yes, *no) {
		t.Error("a grant compares snapshots, and this property is not part of one")
	}
}
