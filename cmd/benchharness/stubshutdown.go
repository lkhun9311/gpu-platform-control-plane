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

package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"time"
)

// stubShutdownGrace bounds how long a signalled stub waits for the responses it is still sending.
// It is shorter than the 30 s the operator leaves after its preStop drain, so the stub ends before the kubelet kills it.
const stubShutdownGrace = 20 * time.Second

// serveUntilSignalled serves on ln until ctx ends, then shuts down without cutting the responses in flight.
//
// The stub used to have no signal handling, so Go's default ended the process within milliseconds of SIGTERM.
// A stream in flight then ended with no reply, and a gateway connection kept alive to this Pod failed on its next use.
// A vLLM engine that drains is rendered with --shutdown-timeout, without which it aborts its open requests on SIGTERM.
// So it finishes them, and a stand-in that does not would fail a rollout that engine survives.
// Shutdown closes the listener and the idle connections, and lets each open response finish before its connection closes.
func serveUntilSignalled(ctx context.Context, srv *http.Server, ln net.Listener, grace time.Duration) error {
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()
	select {
	case err := <-served:
		return err
	case <-ctx.Done():
	}
	sctx, cancel := context.WithTimeout(context.Background(), grace)
	defer cancel()
	err := srv.Shutdown(sctx)
	// Serve returns ErrServerClosed as soon as Shutdown begins, so only another error is news.
	if serr := <-served; serr != nil && !errors.Is(serr, http.ErrServerClosed) && err == nil {
		err = serr
	}
	return err
}
