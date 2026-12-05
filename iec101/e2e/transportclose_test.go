// SPDX-License-Identifier: MIT

package e2e

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	iec60870 "github.com/otfabric/go-iec60870-5"
	"github.com/otfabric/go-iec60870-5/iec101"
	"github.com/otfabric/go-iec60870-5/iec101/client"
	"github.com/otfabric/go-iec60870-5/iec101/server"
	"github.com/otfabric/go-iec60870-5/internal/testutil/leakcheck"
)

// closeConn is a transport whose Close runs onClose first, and with
// panicAfter set panics after closing.
type closeConn struct {
	net.Conn
	onClose    func()
	panicAfter bool
}

func (c *closeConn) Close() error {
	if c.onClose != nil {
		c.onClose()
	}
	err := c.Conn.Close()
	if c.panicAfter {
		panic("transport")
	}
	return err
}

// closer is what the transport tests do with a station.
type closer interface {
	Close() error
	Shutdown(context.Context) error
}

// transportStations starts a client and a server on a pipe; the station
// named by which closes its transport through onClose. It returns that
// station and the other.
func transportStations(t *testing.T, mode iec101.Mode, which string, onClose func()) (closer, closer) {
	t.Helper()
	return transportStationsOn(t, mode, which, &closeConn{onClose: onClose})
}

// transportStationsOn is transportStations with the transport given.
func transportStationsOn(t *testing.T, mode iec101.Mode, which string, conn *closeConn) (closer, closer) {
	t.Helper()
	p := iec101.DefaultParams()
	p.Mode = mode
	a, b := net.Pipe()
	ct, st := a, b
	if which == "client" {
		conn.Conn, ct = a, conn
	} else {
		conn.Conn, st = b, conn
	}
	s, err := server.New(st, server.Config{Params: p, LinkAddr: 3, Remote: 1, CommonAddr: ca})
	if err != nil {
		t.Fatal(err)
	}
	c, err := client.New(ct, client.Config{Params: p, LinkAddr: 3, OwnAddr: 1})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := c.WaitUp(ctx); err != nil {
		t.Fatal(err)
	}
	if which == "client" {
		return c, s
	}
	return s, c
}

// Shutdown(ctx) of a serial station returns when ctx ends, and Close after
// the drain timeout, while the transport's Close blocks: the close goes on
// and completes when it has returned. Both fail at v0.21.0, where the
// transport's Close ran on the caller before the wait.
func TestSerialShutdownIsBoundedWhileTheTransportCloseBlocks(t *testing.T) {
	for _, mode := range modes {
		for _, which := range []string{"client", "server"} {
			for _, how := range []string{"Shutdown(1s)", "Close"} {
				t.Run(mode.String()+"/"+which+"/"+how, func(t *testing.T) {
					leakcheck.Bubble(t, 30*time.Second, func(t *testing.T) {
						var once sync.Once
						entered, release := make(chan struct{}), make(chan struct{})
						x, other := transportStations(t, mode, which, func() {
							once.Do(func() { close(entered) })
							<-release
						})
						bound := iec60870.DefaultDrainTimeout
						stop := x.Close
						if how != "Close" {
							bound = time.Second
							stop = func() error {
								ctx, cancel := context.WithTimeout(context.Background(), bound)
								defer cancel()
								return x.Shutdown(ctx)
							}
						}
						type result struct {
							err  error
							took time.Duration
						}
						done := make(chan result, 1)
						go func() {
							start := time.Now()
							err := stop()
							done <- result{err, time.Since(start)}
						}()
						select {
						case r := <-done:
							var se *iec60870.ShutdownError
							if !errors.As(r.err, &se) || !errors.Is(r.err, context.DeadlineExceeded) || r.took != bound {
								t.Errorf("%s while the transport's Close blocks = %v after %v, want a ShutdownError after %v", how, r.err, r.took, bound)
							}
						case <-time.After(bound + time.Second):
							t.Errorf("%s while the transport's Close blocks has not returned %v after its bound", how, time.Second)
							<-entered
							close(release)
							<-done
							release = nil
						}
						if release != nil {
							<-entered
							close(release)
						}
						if err := x.Close(); err != nil {
							t.Errorf("Close after the transport's Close returned: %v", err)
						}
						_ = other.Close()
					})
				})
			}
		}
	}
}

// Close from the transport's Close returns at once: it runs as the
// station's own work, which the close does not wait for.
func TestSerialCloseFromTheTransportClose(t *testing.T) {
	for _, mode := range modes {
		for _, which := range []string{"client", "server"} {
			t.Run(mode.String()+"/"+which, func(t *testing.T) {
				leakcheck.Bubble(t, 30*time.Second, func(t *testing.T) {
					var x atomic.Pointer[closer]
					var inner error
					var took time.Duration
					var once sync.Once
					st, other := transportStations(t, mode, which, func() {
						once.Do(func() {
							start := time.Now()
							inner = (*x.Load()).Close()
							took = time.Since(start)
						})
					})
					x.Store(&st)
					if err := st.Close(); err != nil {
						t.Errorf("Close: %v", err)
					}
					if inner != nil || took != 0 {
						t.Errorf("Close from the transport's Close = %v after %v, want nil at once", inner, took)
					}
					_ = other.Close()
				})
			})
		}
	}
}

// A transport Close that panics (here after closing) is logged and
// returned as an error of the first Close; the station closes, and later
// Close calls return nil. At v0.21.0 the panic ended the process.
func TestSerialTransportCloseThatPanics(t *testing.T) {
	for _, mode := range modes {
		for _, which := range []string{"client", "server"} {
			t.Run(mode.String()+"/"+which, func(t *testing.T) {
				leakcheck.Bubble(t, 30*time.Second, func(t *testing.T) {
					x, other := transportStationsOn(t, mode, which, &closeConn{panicAfter: true})
					err := x.Close()
					if err == nil || !strings.Contains(err.Error(), "transport Close") {
						t.Errorf("Close with a transport Close that panics = %v, want an error naming it", err)
					}
					if err := x.Close(); err != nil {
						t.Errorf("second Close = %v, want nil", err)
					}
					_ = other.Close()
				})
			})
		}
	}
}
