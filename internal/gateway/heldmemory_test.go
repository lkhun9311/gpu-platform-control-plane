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

package gateway

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	. "github.com/onsi/gomega"
)

// The measurement of what one held request costs a gateway process (issue #1154).
//
// The gateway runs alone in a child process, so the clients and the engine stub are not in the memory that is read.
// Each cell and repetition gets a fresh child, because resident memory does not fall when a heap shrinks and one
// cell's requests would otherwise be counted in the next cell's baseline.
//
// It is a measurement and not a check, so it runs only when asked:
//
//	GATEWAY_HELD_MEMORY_OUT=<file.tsv> go test ./internal/gateway -run '^TestHeldRequestMemory$' -count=1 -v
//
// It refuses to write a row whose requests were not all held in the state the cell names.
const (
	heldMemoryOutEnv      = "GATEWAY_HELD_MEMORY_OUT"
	heldMemoryUpstreamEnv = "GATEWAY_HELD_MEMORY_UPSTREAM"
	heldMemoryMarker      = "HELDMEM "
)

// heldMemorySample is one reading of the gateway process, taken by the process itself.
type heldMemorySample struct {
	Held int `json:"held"`
	// HeapInuse and StackInuse are read before the collection below, so they include garbage not yet collected.
	HeapInuse  uint64 `json:"heap_inuse"`
	StackInuse uint64 `json:"stack_inuse"`
	Sys        uint64 `json:"sys"`
	RSS        uint64 `json:"rss"`
	// HeapLive is the heap in use after a forced collection, which is what the held requests still reference.
	HeapLive   uint64 `json:"heap_live"`
	Goroutines int    `json:"goroutines"`
}

// residentBytes reads this process's resident set from the kernel, which is what a cgroup memory limit is charged for.
func residentBytes() (uint64, error) {
	b, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return 0, err
	}
	f := strings.Fields(string(b))
	if len(f) < 2 {
		return 0, fmt.Errorf("unexpected /proc/self/statm: %q", b)
	}
	pages, err := strconv.ParseUint(f[1], 10, 64)
	return pages * uint64(os.Getpagesize()), err
}

// TestHeldRequestMemoryGateway is the child: a gateway on a loopback port that reports its own memory.
func TestHeldRequestMemoryGateway(t *testing.T) {
	upstream := os.Getenv(heldMemoryUpstreamEnv)
	if upstream == "" {
		t.Skip("the child of TestHeldRequestMemory; it does nothing on its own")
	}
	RegisterTestingT(t)
	s := newReplicaServer(upstream, ReplicaLimits{})
	api := httptest.NewServer(s.Handler())
	defer api.Close()
	mem := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		rss, err := residentBytes()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		n, _ := s.replica.held()
		out := heldMemorySample{Held: n, HeapInuse: m.HeapInuse, StackInuse: m.StackInuse, Sys: m.Sys, RSS: rss,
			Goroutines: runtime.NumGoroutine()}
		runtime.GC()
		runtime.ReadMemStats(&m)
		out.HeapLive = m.HeapInuse
		_ = json.NewEncoder(w).Encode(out)
	}))
	defer mem.Close()
	fmt.Println(heldMemoryMarker + api.Listener.Addr().String() + " " + mem.URL)
	// The parent closes this pipe when it has its readings.
	_, _ = io.Copy(io.Discard, os.Stdin)
}

// heldMemoryStub is the engine the child gateway forwards to.
type heldMemoryStub struct {
	*httptest.Server
	hold    atomic.Bool
	arrived atomic.Int64
	release chan struct{}
}

func newHeldMemoryStub() *heldMemoryStub {
	u := &heldMemoryStub{release: make(chan struct{})}
	u.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		stream := strings.Contains(string(body[max(0, len(body)-40):]), `"stream":true`)
		if stream {
			// A stream is held after its first frame, which is where a slow engine or a slow reader leaves it.
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n"))
			w.(http.Flusher).Flush()
		}
		if u.hold.Load() {
			u.arrived.Add(1)
			select {
			case <-u.release:
			case <-r.Context().Done():
				return
			}
		}
		if stream {
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
			return
		}
		_, _ = w.Write([]byte(`{"choices":[]}`))
	}))
	return u
}

type heldMemoryCell struct {
	name      string
	bodyBytes int
	stream    bool
	// withhold is how many bytes of the body are never sent, which leaves the request in its upload.
	withhold int
	n        int
}

func heldMemoryBody(size int, stream bool) string {
	tail := `"}]}`
	if stream {
		tail = `"}],"stream":true}`
	}
	head := `{"model":"` + testModel + `","messages":[{"role":"user","content":"`
	return head + strings.Repeat("a", max(2, size-len(head)-len(tail))) + tail
}

func readHeldMemory(url string) (heldMemorySample, error) {
	var s heldMemorySample
	resp, err := http.Get(url) //nolint:gosec // a loopback address this test started
	if err != nil {
		return s, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return s, fmt.Errorf("the gateway's memory reading answered %d", resp.StatusCode)
	}
	return s, json.NewDecoder(resp.Body).Decode(&s)
}

// measureHeldMemory runs one cell once in a fresh gateway process and returns the readings with nothing and with n held.
func measureHeldMemory(t *testing.T, c heldMemoryCell) (base, held heldMemorySample) {
	t.Helper()
	up := newHeldMemoryStub()
	defer up.Close()
	defer close(up.release)

	child := exec.Command(os.Args[0], "-test.run", "^TestHeldRequestMemoryGateway$", "-test.count=1") //nolint:gosec // this test binary
	child.Env = append(os.Environ(), heldMemoryUpstreamEnv+"="+up.URL)
	child.Stderr = os.Stderr
	stdin, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stdin.Close(); _ = child.Wait() }()
	var api, mem string
	sc := bufio.NewScanner(stdout)
	for sc.Scan() {
		if rest, ok := strings.CutPrefix(sc.Text(), heldMemoryMarker); ok {
			f := strings.Fields(rest)
			api, mem = f[0], f[1]
			break
		}
	}
	if api == "" {
		t.Fatalf("the gateway process never printed its addresses: %v", sc.Err())
	}
	go func() { _, _ = io.Copy(io.Discard, stdout) }()

	body := heldMemoryBody(c.bodyBytes, c.stream)
	request := fmt.Sprintf("POST /v1/chat/completions HTTP/1.1\r\nHost: gw\r\nAuthorization: Bearer %s\r\n"+
		"Content-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", testKey, len(body), body)

	// Warm the process with requests that complete, so the baseline already has its pools, its first connections and
	// one body's worth of buffers, and the difference is the held requests alone.
	for range 20 {
		req, err := http.NewRequest(http.MethodPost, "http://"+api+"/v1/chat/completions", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+testKey)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: a warm-up request answered %d, so the cell's requests would not be held where it says", c.name, resp.StatusCode)
		}
	}
	http.DefaultClient.CloseIdleConnections()
	time.Sleep(300 * time.Millisecond)
	if base, err = readHeldMemory(mem); err != nil {
		t.Fatal(err)
	}
	if base.Held != 0 {
		t.Fatalf("%s: the baseline still held %d requests", c.name, base.Held)
	}

	up.hold.Store(true)
	conns := make([]net.Conn, 0, c.n)
	defer func() {
		for _, conn := range conns {
			_ = conn.Close()
		}
	}()
	var wg sync.WaitGroup
	var failed atomic.Int64
	for range c.n {
		conn, err := net.Dial("tcp", api)
		if err != nil {
			t.Fatal(err)
		}
		conns = append(conns, conn)
		wg.Go(func() {
			if _, err := io.WriteString(conn, request[:len(request)-c.withhold]); err != nil {
				failed.Add(1)
			}
		})
	}
	wg.Wait()
	if failed.Load() != 0 {
		t.Fatalf("%s: %d of %d requests could not be written", c.name, failed.Load(), c.n)
	}
	wantArrived := int64(c.n)
	if c.withhold > 0 {
		wantArrived = 0
	}
	deadline := time.Now().Add(60 * time.Second)
	for {
		if held, err = readHeldMemory(mem); err != nil {
			t.Fatal(err)
		}
		if held.Held == c.n && up.arrived.Load() == wantArrived {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: the gateway held %d of %d and the engine %d of %d; refusing to report a figure for a state that was not reached",
				c.name, held.Held, c.n, up.arrived.Load(), wantArrived)
		}
		time.Sleep(100 * time.Millisecond)
	}
	// One more second, so a stream's first frame has passed through and an upload's sent bytes have all been read.
	time.Sleep(time.Second)
	if held, err = readHeldMemory(mem); err != nil {
		t.Fatal(err)
	}
	if held.Held != c.n || up.arrived.Load() != wantArrived {
		t.Fatalf("%s: the held state did not last until the reading", c.name)
	}
	return base, held
}

func TestHeldRequestMemory(t *testing.T) {
	out := os.Getenv(heldMemoryOutEnv)
	if out == "" {
		t.Skip("a measurement, not a check: set " + heldMemoryOutEnv + " to the file its rows go to")
	}
	const mb = 1000000
	cells := []heldMemoryCell{
		{name: "short-plain", bodyBytes: 100, n: 500},
		{name: "short-stream", bodyBytes: 100, stream: true, n: 500},
		{name: "1mb-plain", bodyBytes: mb, n: 100},
		{name: "1mb-stream", bodyBytes: mb, stream: true, n: 100},
		{name: "1mb-upload-half", bodyBytes: mb, withhold: mb / 2, n: 100},
		{name: "1mb-upload-last-byte", bodyBytes: mb, withhold: 1, n: 100},
	}
	f, err := os.Create(out)
	if err != nil {
		t.Fatal(err)
	}
	// A row that could not be written is a repetition missing from the file, so it stops the measurement.
	write := func(format string, args ...any) {
		if _, err := fmt.Fprintf(f, format, args...); err != nil {
			t.Fatal(err)
		}
	}
	defer func() {
		if err := f.Close(); err != nil {
			t.Error(err)
		}
	}()
	write("cell\tbody_bytes\tstream\twithheld_bytes\trep\tn\tstate\theld\theap_inuse\tstack_inuse\tsys\trss\theap_live\tgoroutines\n")
	write("# %s %s/%s GOMAXPROCS=%d GOGC=%q GOMEMLIMIT=%q\n", runtime.Version(), runtime.GOOS, runtime.GOARCH,
		runtime.GOMAXPROCS(0), os.Getenv("GOGC"), os.Getenv("GOMEMLIMIT"))
	for _, c := range cells {
		for rep := 1; rep <= 3; rep++ {
			base, held := measureHeldMemory(t, c)
			for _, row := range []struct {
				state string
				s     heldMemorySample
			}{{"base", base}, {"held", held}} {
				write("%s\t%d\t%t\t%d\t%d\t%d\t%s\t%d\t%d\t%d\t%d\t%d\t%d\t%d\n", c.name, c.bodyBytes, c.stream, c.withhold, rep,
					c.n, row.state, row.s.Held, row.s.HeapInuse, row.s.StackInuse, row.s.Sys, row.s.RSS, row.s.HeapLive, row.s.Goroutines)
			}
			per := func(a, b uint64) float64 { return (float64(b) - float64(a)) / float64(c.n) }
			t.Logf("%-22s rep %d n %d: per held request heap live %.0f B, stack %.0f B, resident %.0f B",
				c.name, rep, c.n, per(base.HeapLive, held.HeapLive), per(base.StackInuse, held.StackInuse), per(base.RSS, held.RSS))
		}
	}
}
