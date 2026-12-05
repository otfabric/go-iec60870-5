// SPDX-License-Identifier: MIT

package e2e_test

import (
	"context"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	iec60870 "github.com/otfabric/go-iec60870-5"
	"github.com/otfabric/go-iec60870-5/asdu"
	"github.com/otfabric/go-iec60870-5/iec104/client"
	"github.com/otfabric/go-iec60870-5/iec104/internal/testutil"
	"github.com/otfabric/go-iec60870-5/iec104/server"
	"github.com/otfabric/go-iec60870-5/internal/testutil/leakcheck"
)

// dialerFunc is a client.Dialer.
type dialerFunc func(ctx context.Context, network, addr string) (net.Conn, error)

func (d dialerFunc) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return d(ctx, network, addr)
}

// infoLogger calls info for every Info entry.
type infoLogger struct{ info func(string) }

func (infoLogger) Debugf(string, ...any)      {}
func (l infoLogger) Infof(f string, _ ...any) { l.info(f) }
func (infoLogger) Warnf(string, ...any)       {}
func (infoLogger) Errorf(string, ...any)      {}

var _ iec60870.Logger = infoLogger{}

// closesAtOnce checks that a Close called from a callback returned nil
// without waiting, in the bubble's fake time.
func closesAtOnce(t *testing.T, what string, took time.Duration, err error) {
	t.Helper()
	if err != nil || took != 0 {
		t.Errorf("Close from %s = %v after %v, want nil at once", what, err, took)
	}
}

// Close from the Dialer, on the goroutine of Connect, of the reconnect loop
// or of a group's dial, returns at once (concurrency.md L10): it cannot
// wait for the goroutine that calls it. The connect then fails.
func TestCloseFromTheDialer(t *testing.T) {
	for _, where := range []string{"Connect", "reconnect", "group"} {
		t.Run(where, func(t *testing.T) {
			leakcheck.Bubble(t, 30*time.Second, func(t *testing.T) {
				srv, ln := c11Server(t)
				var calls atomic.Int32
				var closeIt func() error
				var took time.Duration
				var cerr error
				closed := make(chan struct{})
				var firstConn net.Conn
				d := dialerFunc(func(ctx context.Context, n, a string) (net.Conn, error) {
					if where == "reconnect" && calls.Add(1) == 1 {
						// Connected; the test then breaks the connection,
						// and the reconnect loop dials.
						conn, err := ln.DialContext(ctx, n, a)
						firstConn = conn
						return conn, err
					}
					start := time.Now()
					cerr = closeIt()
					took = time.Since(start)
					close(closed)
					return ln.DialContext(ctx, n, a)
				})
				opts := []client.Option{client.WithDialer(d), client.WithParams(testutil.Params())}
				if where == "reconnect" {
					opts = append(opts, client.WithReconnect(client.Reconnect{MinDelay: 100 * time.Millisecond}))
				}
				var connect func(context.Context) error
				if where == "group" {
					g, err := client.NewGroup([]string{"a:2404"}, opts...)
					if err != nil {
						t.Fatal(err)
					}
					closeIt, connect = g.Close, g.Connect
				} else {
					c, err := client.New("station:2404", opts...)
					if err != nil {
						t.Fatal(err)
					}
					closeIt, connect = c.Close, c.Connect
				}
				if where == "reconnect" {
					c11Connect(connect)
					_ = firstConn.Close()
				} else {
					go c11Connect(connect)
				}
				<-closed
				closesAtOnce(t, "the Dialer", took, cerr)
				if err := closeIt(); err != nil {
					t.Errorf("Close after the Dialer returned: %v", err)
				}
				_ = srv.Close()
				_ = ln.Close()
			})
		})
	}
}

// Close from the Logger on the goroutine of Serve (its "listening" entry)
// returns at once, and Serve returns ErrServerClosed.
func TestCloseFromTheServeLogger(t *testing.T) {
	leakcheck.Bubble(t, 30*time.Second, func(t *testing.T) {
		var sp atomic.Pointer[server.Server]
		var once sync.Once
		var took time.Duration
		var cerr error
		l := infoLogger{info: func(string) {
			once.Do(func() {
				start := time.Now()
				cerr = sp.Load().Close()
				took = time.Since(start)
			})
		}}
		srv, err := server.New(server.HandlerFunc(func(*server.Session, *asdu.ASDU) {}),
			server.WithParams(testutil.Params()), server.WithLogger(l))
		if err != nil {
			t.Fatal(err)
		}
		sp.Store(srv)
		ln := newPipeListener()
		if err := srv.Serve(ln); err != server.ErrServerClosed {
			t.Errorf("Serve = %v, want ErrServerClosed", err)
		}
		// The Logger runs on a lane: wait for the call that closed.
		if err := srv.FlushObservations(context.Background()); err != nil {
			t.Fatal(err)
		}
		closesAtOnce(t, "the Logger on Serve's goroutine", took, cerr)
		if err := srv.Close(); err != nil {
			t.Errorf("Close after Serve returned: %v", err)
		}
	})
}
