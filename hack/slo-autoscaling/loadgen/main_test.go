package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// failingConn refuses every write once armed, as a kept-alive connection to an engine that has gone away does.
type failingConn struct {
	net.Conn
	armed *atomic.Bool
}

func (c failingConn) Write(p []byte) (int, error) {
	if c.armed.Load() {
		return 0, errors.New("write: broken pipe")
	}
	return c.Conn.Write(p)
}

// The second request goes out on a reused connection that is dead.
// The registration counts that as a broken request.
// So the row must carry the failure and no second connection may be dialed for it.
// Mutation that turns it red: leave GetBody set in send.
func TestADeadKeptAliveConnectionIsRecordedNotResent(t *testing.T) {
	var served atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		served.Add(1)
		_, _ = fmt.Fprint(w, "data: {\"chunk\":0}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()
	var dials atomic.Int64
	var armed atomic.Bool
	tr := &http.Transport{MaxIdleConnsPerHost: 600, DialContext: func(ctx context.Context, n, a string) (net.Conn, error) {
		c, err := (&net.Dialer{}).DialContext(ctx, n, a)
		if err != nil {
			return nil, err
		}
		if dials.Add(1) == 1 {
			return failingConn{c, &armed}, nil
		}
		return c, nil
	}}
	client := &http.Client{Transport: tr}
	if first := send(client, srv.URL, 0, 0); !first.Done || first.Err != "" {
		t.Fatalf("the first request did not complete: %+v", first)
	}
	armed.Store(true)
	second := send(client, srv.URL, 1, 0)
	if second.Err == "" || second.Done {
		t.Errorf("the request on the dead connection was recorded as clean: %+v", second)
	}
	if dials.Load() != 1 || served.Load() != 1 {
		t.Errorf("%d connection(s) dialed and %d request(s) served, want 1 and 1: the request was sent again",
			dials.Load(), served.Load())
	}
}
