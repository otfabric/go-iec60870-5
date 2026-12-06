// SPDX-License-Identifier: MIT

package e2e

import (
	"context"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"
	"github.com/otfabric/go-iec60870-5/iec101"
	"github.com/otfabric/go-iec60870-5/iec101/client"
	"github.com/otfabric/go-iec60870-5/internal/lane"
	"github.com/otfabric/go-iec60870-5/internal/testutil/leakcheck"
	"github.com/otfabric/go-iec60870-5/link"
)

// warnLogger calls warn for every Warn entry.
type warnLogger struct{ warn func(string) }

func (warnLogger) Debugf(string, ...any)      {}
func (warnLogger) Infof(string, ...any)       {}
func (l warnLogger) Warnf(f string, a ...any) { l.warn(fmt.Sprintf(f, a...)) }
func (warnLogger) Errorf(string, ...any)      {}

// balancedWithLogger starts a balanced client with logger and a raw
// balanced peer that has initialized its link to the client.
func balancedWithLogger(t *testing.T, logger warnLogger) (*client.Client, *link.Balanced) {
	t.Helper()
	a, b := net.Pipe()
	p := params(iec101.ModeBalanced)
	peer, err := link.NewBalanced(b, p.Link, link.BalancedConfig{Addr: 3, Remote: 1}, rawPeer{})
	if err != nil {
		t.Fatal(err)
	}
	c, err := client.New(a, client.Config{Params: p, LinkAddr: 3, OwnAddr: 1, Logger: logger})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := c.WaitUp(ctx); err != nil {
		t.Fatal(err)
	}
	if err := peer.Init(ctx); err != nil {
		t.Fatal(err)
	}
	return c, peer
}

// The balanced client's Logger does not run on the link reader: while it
// is held on the entry of an undecodable ASDU, the link still confirms the
// peer's user data, and Close does not wait for the Logger (ADR-0021
// Decision 4: logging drops and counts).
func TestBalancedLoggerDoesNotHoldTheLink(t *testing.T) {
	leakcheck.Bubble(t, 30*time.Second, func(t *testing.T) {
		var once sync.Once
		entered, release := make(chan struct{}), make(chan struct{})
		c, peer := balancedWithLogger(t, warnLogger{warn: func(f string) {
			if strings.Contains(f, "undecodable") {
				once.Do(func() { close(entered) })
				<-release
			}
		}})
		var opened sync.Once
		open := func() { opened.Do(func() { close(release) }) }
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := peer.Send(ctx, []byte{0xFF}); err != nil {
			t.Errorf("undecodable user data: %v; the link reader waits for the Logger", err)
			open()
			_ = c.Close()
			_ = peer.Close()
			return
		}
		<-entered
		raw, err := asdu.New(asdu.CauseSpontaneous, ca, asdu.SinglePoint{IOA: 1, Value: true}).Encode(params(iec101.ModeBalanced).ASDU)
		if err != nil {
			t.Fatal(err)
		}
		if err := peer.Send(ctx, raw); err != nil {
			t.Errorf("user data while the Logger is held: %v; the link reader waits for the Logger", err)
		}
		start := time.Now()
		if err := c.Close(); err != nil || time.Since(start) != 0 {
			t.Errorf("Close while the Logger is held = %v after %v, want nil at once", err, time.Since(start))
		}
		// The held call is accounted: in AbandonedTotal, and in Abandoned
		// until it returns.
		if n, total := c.Abandoned(), c.AbandonedTotal(); n != 1 || total != 1 {
			t.Errorf("after the close, with the Logger held: Abandoned %d, AbandonedTotal %d; want 1 and 1", n, total)
		}
		open()
		lane.Settle()
		if n, total := c.Abandoned(), c.AbandonedTotal(); n != 0 || total != 1 {
			t.Errorf("after the release: Abandoned %d, AbandonedTotal %d; want 0 and 1", n, total)
		}
		_ = peer.Close()
	})
}

// Close from the balanced client's Logger, on an entry the link reader
// wrote, returns: the Logger is not on the reader.
func TestCloseFromTheBalancedLogger(t *testing.T) {
	leakcheck.Bubble(t, 30*time.Second, func(t *testing.T) {
		var cp *client.Client
		var mu sync.Mutex
		var once sync.Once
		closed := make(chan error, 1)
		c, peer := balancedWithLogger(t, warnLogger{warn: func(f string) {
			if strings.Contains(f, "undecodable") {
				once.Do(func() {
					mu.Lock()
					x := cp
					mu.Unlock()
					closed <- x.Close()
				})
			}
		}})
		mu.Lock()
		cp = c
		mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = peer.Send(ctx, []byte{0xFF})
		if err := <-closed; err != nil {
			t.Errorf("Close from the Logger = %v", err)
		}
		_ = peer.Close()
	})
}
