// SPDX-License-Identifier: MIT

package e2e

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	iec60870 "github.com/otfabric/go-iec60870-5"
	"github.com/otfabric/go-iec60870-5/asdu"
	"github.com/otfabric/go-iec60870-5/iec101"
	"github.com/otfabric/go-iec60870-5/iec101/client"
	"github.com/otfabric/go-iec60870-5/iec101/server"
	"github.com/otfabric/go-iec60870-5/internal/testutil/leakcheck"
)

// Close and Shutdown(context.Background()) of the serial stations wait for
// application code at most the drain timeout, the default or
// Config.DrainTimeout: the client's OnState on the poller or supervisor,
// and the server's Handler.
func TestSerialCloseIsBoundedWhileACallbackBlocks(t *testing.T) {
	for _, mode := range []iec101.Mode{iec101.ModeUnbalanced, iec101.ModeBalanced} {
		for _, where := range []string{"client OnState(StateUp)", "server Handler"} {
			for _, how := range []string{"Close", "Shutdown(Background)", "Close with Config.DrainTimeout"} {
				t.Run(mode.String()+"/"+where+"/"+how, func(t *testing.T) {
					leakcheck.Bubble(t, 30*time.Second, func(t *testing.T) {
						serialCloseIsBounded(t, mode, where, how)
					})
				})
			}
		}
	}
}

func serialCloseIsBounded(t *testing.T, mode iec101.Mode, where, how string) {
	var once sync.Once
	entered, release := make(chan struct{}), make(chan struct{})
	hold := func() {
		once.Do(func() { close(entered) })
		<-release
	}
	bound := iec60870.DefaultDrainTimeout
	var drain time.Duration
	if how == "Close with Config.DrainTimeout" {
		drain = 1500 * time.Millisecond
		bound = drain
	}
	p := iec101.DefaultParams()
	p.Mode = mode
	var onState func(iec101.State, error)
	h := server.HandlerFunc(func(*server.Server, *asdu.ASDU) {})
	if where == "server Handler" {
		h = func(*server.Server, *asdu.ASDU) { hold() }
	} else {
		onState = func(st iec101.State, _ error) {
			if st == iec101.StateUp {
				hold()
			}
		}
	}
	a, b := net.Pipe()
	s, err := server.New(b, server.Config{Params: p, LinkAddr: 3, Remote: 1, CommonAddr: ca, Handler: h, DrainTimeout: drain})
	if err != nil {
		t.Fatal(err)
	}
	c, err := client.New(a, client.Config{Params: p, LinkAddr: 3, OwnAddr: 1, OnState: onState, DrainTimeout: drain})
	if err != nil {
		t.Fatal(err)
	}
	x := interface {
		Close() error
		Shutdown(context.Context) error
		Abandoned() int
	}(c)
	if where == "server Handler" {
		x = s
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = c.WaitUp(ctx)
		go func() { _ = c.Send(ctx, asdu.New(asdu.CauseActivation, ca, asdu.SingleCommand{IOA: 1})) }()
	}
	<-entered
	stop := x.Close
	if how == "Shutdown(Background)" {
		stop = func() error { return x.Shutdown(context.Background()) }
	}
	start := time.Now()
	done := make(chan error, 1)
	go func() { done <- stop() }()
	time.Sleep(bound + time.Second)
	select {
	case err := <-done:
		var se *iec60870.ShutdownError
		if !errors.As(err, &se) || se.Running != 1 || !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s with the callback held = %v, want a ShutdownError counting 1", how, err)
		}
		if n := x.Abandoned(); n != 1 {
			t.Errorf("Abandoned = %d with the callback held, want 1", n)
		}
	default:
		t.Errorf("%s has not returned after %v while the callback is held; the bound is %v", how, time.Since(start), bound)
		close(release)
		if err := <-done; err != nil {
			t.Logf("close after the release: %v", err)
		}
		return
	}
	close(release)
	if err := x.Close(); err != nil {
		t.Errorf("Close after the release: %v", err)
	}
	if n := x.Abandoned(); n != 0 {
		t.Errorf("Abandoned = %d once the close is complete, want 0", n)
	}
	_ = c.Close()
	_ = s.Close()
}
