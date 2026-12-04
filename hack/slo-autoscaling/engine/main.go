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

// Command engine is a CPU stand-in for a serving engine, for the SLO autoscaling lab.
// It runs no model.
// It holds at most --capacity streams at once and queues the rest, and it reports that queue and that occupancy under the two vLLM series the autoscaler reads.
// Its delays are fixed sleeps, so nothing it reports says how fast any engine serves.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"
)

// engine is the queue and the slots.
type engine struct {
	slots       chan struct{}
	waiting     atomic.Int64
	running     atomic.Int64
	metricsDown atomic.Bool
	chunks      int
	chunkDelay  time.Duration
}

// stream answers one request: it waits for a slot, sends a first chunk at once, and then one chunk per delay.
// The first byte therefore leaves when the request leaves the queue, so the client's first-byte wait is this stub's queue wait.
func (e *engine) stream(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	e.waiting.Add(1)
	select {
	case e.slots <- struct{}{}:
		e.waiting.Add(-1)
	case <-r.Context().Done():
		e.waiting.Add(-1)
		return
	}
	e.running.Add(1)
	defer func() {
		e.running.Add(-1)
		<-e.slots
	}()
	flusher, _ := w.(http.Flusher)
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	for i := range e.chunks {
		if i > 0 {
			time.Sleep(e.chunkDelay)
		}
		if _, err := fmt.Fprintf(w, "data: {\"chunk\":%d}\n\n", i); err != nil {
			return
		}
		if flusher != nil {
			flusher.Flush()
		}
	}
	_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
}

func (e *engine) metrics(w http.ResponseWriter, _ *http.Request) {
	if e.metricsDown.Load() {
		http.Error(w, "metrics source turned off by the lab", http.StatusServiceUnavailable)
		return
	}
	capacity := float64(cap(e.slots))
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	_, _ = fmt.Fprintf(w, "# TYPE vllm:num_requests_waiting gauge\nvllm:num_requests_waiting{model_name=\"stub\"} %d\n", e.waiting.Load())
	_, _ = fmt.Fprintf(w, "# TYPE vllm:num_requests_running gauge\nvllm:num_requests_running{model_name=\"stub\"} %d\n", e.running.Load())
	// Occupied slots stand in for KV-cache blocks: a running stream holds its share until it ends.
	_, _ = fmt.Fprintf(w, "# TYPE vllm:kv_cache_usage_perc gauge\nvllm:kv_cache_usage_perc{model_name=\"stub\"} %g\n", float64(e.running.Load())/capacity)
}

// admin turns the metrics endpoint off and on, so the lab can take the autoscaler's signal away while serving continues.
func (e *engine) admin(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Query().Get("metrics") {
	case "down":
		e.metricsDown.Store(true)
	case "up":
		e.metricsDown.Store(false)
	default:
		http.Error(w, "metrics=down|up", http.StatusBadRequest)
		return
	}
	_, _ = fmt.Fprintln(w, "ok")
}

func main() {
	// The controller starts the generic container with --model and --model-path, which this stub accepts and ignores.
	flag.String("model", "", "ignored")
	flag.String("model-path", "", "ignored")
	port := flag.Int("port", 8080, "listen port")
	capacity := flag.Int("capacity", 4, "streams served at once")
	chunks := flag.Int("chunks", 20, "chunks per stream")
	chunkDelay := flag.Duration("chunk-delay", 100*time.Millisecond, "sleep between chunks")
	flag.Parse()

	e := &engine{slots: make(chan struct{}, *capacity), chunks: *chunks, chunkDelay: *chunkDelay}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/completions", e.stream)
	mux.HandleFunc("/v1/chat/completions", e.stream)
	mux.HandleFunc("/metrics", e.metrics)
	mux.HandleFunc("/admin", e.admin)
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprintln(w, "ok") })
	srv := &http.Server{Addr: fmt.Sprintf(":%d", *port), Handler: mux, ReadHeaderTimeout: 10 * time.Second}

	// SIGTERM finishes the streams in flight rather than cutting them, so a stream that outlives the preStop drain is not the stub's fault.
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM, syscall.SIGINT)
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		<-stop
		log.Printf("shutdown: waiting=%d running=%d", e.waiting.Load(), e.running.Load())
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}()
	log.Printf("engine stub on :%d capacity=%d chunks=%d delay=%s", *port, *capacity, *chunks, *chunkDelay)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
	// ListenAndServe returns as soon as Shutdown begins, so exiting here would cut the streams Shutdown is still waiting for.
	// The lab's first step run lost one stream that way (docs/20_SLO_AUTOSCALING.md).
	<-drained
	log.Printf("shutdown done")
}
