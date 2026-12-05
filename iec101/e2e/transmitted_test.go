// SPDX-License-Identifier: MIT

package e2e

import (
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"
	"github.com/otfabric/go-iec60870-5/ft12"
	"github.com/otfabric/go-iec60870-5/iec101"
	"github.com/otfabric/go-iec60870-5/iec101/client"
	"github.com/otfabric/go-iec60870-5/iec101/server"
	"github.com/otfabric/go-iec60870-5/internal/testutil/serialline"
	"github.com/otfabric/go-iec60870-5/link"
	"github.com/otfabric/go-iec60870-5/telecontrol"
)

// TestTransmittedRequestHeldWhenItsLinkExchangeFails: the station takes a
// command but none of its link acknowledgements reaches the client, so the
// link exchange fails and the link goes down. After the link is up again
// the station sends that command's positive confirmation, and refuses an
// identical second command. The first command was transmitted, so it stays
// held: the second returns ErrBusy and ErrPending at once and does not take
// the first one's confirmation. Fake clock of testing/synctest.
func TestTransmittedRequestHeldWhenItsLinkExchangeFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b := serialline.Pair()
		peer := serialline.NewPeer(t, b, ft12.Params{AddrSize: 1})
		rs := serialline.NewRawSecondary(peer, 3)
		p := params(iec101.ModeUnbalanced)
		p.Link.Timeout = 300 * time.Millisecond
		cmd := asdu.SingleCommand{IOA: 500, Value: true}
		req := asdu.New(asdu.CauseActivation, ca, cmd)
		encode := func(x *asdu.ASDU) []byte {
			raw, err := x.Encode(p.ASDU)
			if err != nil {
				t.Fatal(err)
			}
			return raw
		}
		var mu sync.Mutex
		mute := false
		var commands atomic.Int32
		rs.OnUserData = func(data []byte) [][]byte {
			switch commands.Add(1) {
			case 1:
				return nil // taken; the confirmation comes later
			default:
				// The first command's late confirmation, then the refusal of
				// this one.
				return [][]byte{encode(req.Reply(asdu.CauseActivationCon, false)), encode(req.Reply(asdu.CauseActivationCon, true))}
			}
		}
		rs.Hook = misbehave(&mu, &mute, func(f ft12.Frame, a [][]byte) [][]byte {
			if serialline.Func(f) == int(link.FuncUserDataConf) {
				return nil // the acknowledgement is lost
			}
			return a
		})
		rs.Start()
		var handled []*asdu.ASDU
		var hmu sync.Mutex
		c, err := client.New(a, client.Config{Params: p, LinkAddr: 3, PollInterval: 10 * time.Millisecond,
			RetryInterval: 50 * time.Millisecond, RequestTimeout: 10 * time.Second, AbandonTimeout: time.Minute,
			Handler: func(x *asdu.ASDU) { hmu.Lock(); handled = append(handled, x); hmu.Unlock() }})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := c.WaitUp(ctx); err != nil {
			t.Fatal(err)
		}

		mu.Lock()
		mute = true
		mu.Unlock()
		err = c.Command(context.Background(), ca, cmd)
		t.Logf("first command: %v (station took %d)", err, commands.Load())
		if err == nil || commands.Load() != 1 {
			t.Fatalf("first command: %v, station took %d commands; want an error after the station took it", err, commands.Load())
		}
		mu.Lock()
		mute = false
		mu.Unlock()
		if err := c.WaitUp(ctx); err != nil {
			t.Fatal(err)
		}

		err = c.Command(context.Background(), ca, cmd)
		t.Logf("second command: %v (station took %d)", err, commands.Load())
		if !errors.Is(err, telecontrol.ErrBusy) || !errors.Is(err, telecontrol.ErrPending) {
			t.Errorf("second command: %v, want ErrBusy and ErrPending while the transmitted first one is held", err)
		}
		if err == nil {
			t.Errorf("the second command took the first one's confirmation; the station refused it")
		}
		synctest.Wait()
	})
}

// TestRequestQueuedAtLinkDownFailsPromptly: a request made while the link
// is up, whose user data waits for the poller while the poller's poll
// fails and the link goes down, returns ErrLinkDown when the link goes
// down, not at its deadline, and is not held: it was never transmitted.
// Fake clock of testing/synctest.
func TestRequestQueuedAtLinkDownFailsPromptly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b := serialline.Pair()
		peer := serialline.NewPeer(t, b, ft12.Params{AddrSize: 1})
		rs := serialline.NewRawSecondary(peer, 3)
		var mu sync.Mutex
		mute := false
		polled := make(chan struct{}, 1)
		var sent atomic.Int32
		rs.OnUserData = func([]byte) [][]byte { sent.Add(1); return nil }
		rs.Hook = misbehave(&mu, &mute, func(f ft12.Frame, _ [][]byte) [][]byte {
			if fn := serialline.Func(f); fn == int(link.FuncRequestClass1) || fn == int(link.FuncRequestClass2) {
				select {
				case polled <- struct{}{}:
				default:
				}
			}
			return nil // the station is gone
		})
		rs.Start()
		p := params(iec101.ModeUnbalanced)
		p.Link.Timeout = 300 * time.Millisecond
		const requestTimeout = 10 * time.Second
		c, err := client.New(a, client.Config{Params: p, LinkAddr: 3, PollInterval: 10 * time.Millisecond,
			RetryInterval: 50 * time.Millisecond, RequestTimeout: requestTimeout, AbandonTimeout: time.Minute})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := c.WaitUp(ctx); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		mute = true
		mu.Unlock()
		<-polled // the poller waits for the answer to a poll that will fail
		if s := c.State(); s != iec101.StateUp {
			t.Fatalf("state %v before the request, want up", s)
		}
		start := time.Now()
		err = c.Command(context.Background(), ca, asdu.SingleCommand{IOA: 500, Value: true})
		d := time.Since(start)
		t.Logf("request queued at link down: %v after %v (station took %d)", err, d, sent.Load())
		// The poll fails after Timeout x (Retries + 1) = 1.2 s.
		if !errors.Is(err, iec101.ErrLinkDown) || d >= 2*time.Second {
			t.Errorf("request: %v after %v; want ErrLinkDown when the link goes down (about 1.2 s), not at RequestTimeout %v", err, d, requestTimeout)
		}
		if sent.Load() != 0 {
			t.Fatalf("station took %d commands, want none", sent.Load())
		}
		mu.Lock()
		mute = false
		mu.Unlock()
		uctx, ucancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer ucancel()
		if err := c.WaitUp(uctx); err != nil {
			t.Fatal(err)
		}
		rctx, rcancel := context.WithTimeout(context.Background(), time.Second)
		defer rcancel()
		if err := c.Command(rctx, ca, asdu.SingleCommand{IOA: 500, Value: true}); errors.Is(err, telecontrol.ErrPending) {
			t.Errorf("the next command: %v; the request that was never transmitted is held", err)
		}
		synctest.Wait()
	})
}

// TestRequestQueuedAtCloseIsNotSent: a request whose user data waits for
// the poller when the client is closed returns an error wrapping ErrClosed
// and telecontrol.ErrNotSent, and the station never sees it. Fake clock of
// testing/synctest.
func TestRequestQueuedAtCloseIsNotSent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b := serialline.Pair()
		peer := serialline.NewPeer(t, b, ft12.Params{AddrSize: 1})
		rs := serialline.NewRawSecondary(peer, 3)
		var mu sync.Mutex
		mute := false
		polled := make(chan struct{}, 1)
		var sent atomic.Int32
		rs.OnUserData = func([]byte) [][]byte { sent.Add(1); return nil }
		rs.Hook = misbehave(&mu, &mute, func(f ft12.Frame, _ [][]byte) [][]byte {
			if fn := serialline.Func(f); fn == int(link.FuncRequestClass1) || fn == int(link.FuncRequestClass2) {
				select {
				case polled <- struct{}{}:
				default:
				}
			}
			return nil // the station is gone
		})
		rs.Start()
		p := params(iec101.ModeUnbalanced)
		p.Link.Timeout = 300 * time.Millisecond
		c, err := client.New(a, client.Config{Params: p, LinkAddr: 3, PollInterval: 10 * time.Millisecond,
			RetryInterval: 50 * time.Millisecond, RequestTimeout: 10 * time.Second, AbandonTimeout: time.Minute})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := c.WaitUp(ctx); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		mute = true
		mu.Unlock()
		<-polled // the poller waits for the answer to a poll
		done := make(chan error, 1)
		go func() { done <- c.Command(context.Background(), ca, asdu.SingleCommand{IOA: 500, Value: true}) }()
		synctest.Wait() // the request waits for the poller
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
		err = <-done
		if !errors.Is(err, iec101.ErrClosed) || !errors.Is(err, telecontrol.ErrNotSent) {
			t.Errorf("request queued at Close: %v, want ErrClosed and ErrNotSent", err)
		}
		if n := sent.Load(); n != 0 {
			t.Errorf("station took %d commands, want none", n)
		}
		synctest.Wait()
	})
}

// TestRequestWithEndedContextIsNotSent: a request whose context has ended
// before it is made is not transmitted, returns an error wrapping
// telecontrol.ErrNotSent and its context's error, and is not held: the
// next identical request is sent, and OnEnded is never told of it.
func TestRequestWithEndedContextIsNotSent(t *testing.T) {
	for _, mode := range modes {
		t.Run(mode.String(), func(t *testing.T) {
			var taken, ended atomic.Int32
			c, s, _, _ := stations(t, mode, func(cc *client.Config, sc *server.Config) {
				cc.AbandonTimeout = 20 * time.Millisecond
				cc.OnEnded = func(telecontrol.Ended) { ended.Add(1) }
				sc.Handler = server.HandlerFunc(func(s *server.Server, a *asdu.ASDU) {
					if a.Type == asdu.C_SC_NA_1 {
						taken.Add(1)
					}
					(&station{}).HandleASDU(s, a)
				})
			})
			defer func() { _ = c.Close(); _ = s.Close() }()
			for i := range 20 {
				err := c.Command(expired(), ca, asdu.SingleCommand{IOA: silentIOA})
				if !errors.Is(err, telecontrol.ErrNotSent) || !errors.Is(err, context.Canceled) {
					t.Fatalf("request %d with an ended context: %v, want ErrNotSent and the context's error", i, err)
				}
			}
			time.Sleep(100 * time.Millisecond) // five abandon timeouts
			if n, m := taken.Load(), ended.Load(); n != 0 || m != 0 {
				t.Errorf("station took %d commands, OnEnded told of %d; want none", n, m)
			}
		})
	}
}

// ackDropper is the station's end of a balanced line that loses the
// station's positive acknowledgements (fixed frames, secondary, function
// 0) while mute is set, as a line that corrupts them would.
type ackDropper struct {
	io.ReadWriteCloser
	mute atomic.Bool
}

func (d *ackDropper) Write(b []byte) (int, error) {
	if d.mute.Load() && len(b) >= 2 && b[0] == 0x10 && b[1]&serialline.PRM == 0 && b[1]&0x0F == 0 {
		return len(b), nil
	}
	return d.ReadWriteCloser.Write(b)
}

// TestTransmittedRequestHeldWhenItsLinkExchangeFailsBalanced is
// TestTransmittedRequestHeldWhenItsLinkExchangeFails on a balanced line
// with this module's server: the station takes the command, its link
// acknowledgements are lost until the client's link exchange fails, and it
// sends the first command's positive confirmation and the refusal of the
// second when the second arrives. The second returns ErrBusy and
// ErrPending without being sent.
func TestTransmittedRequestHeldWhenItsLinkExchangeFailsBalanced(t *testing.T) {
	a, b := serialline.Pair()
	end := &ackDropper{ReadWriteCloser: b}
	p := params(iec101.ModeBalanced)
	var mu sync.Mutex
	var first *asdu.ASDU
	var taken atomic.Int32
	s, err := server.New(end, server.Config{Params: p, LinkAddr: 3, Remote: 1, CommonAddr: ca, RetryInterval: 50 * time.Millisecond,
		Handler: server.HandlerFunc(func(s *server.Server, x *asdu.ASDU) {
			if x.Type != asdu.C_SC_NA_1 {
				(&station{}).HandleASDU(s, x)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			if taken.Add(1) == 1 {
				first = x // the confirmation comes later
				return
			}
			_ = s.Send(first.Reply(asdu.CauseActivationCon, false))
			_ = s.Send(x.Reply(asdu.CauseActivationCon, true))
		})})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	c, err := client.New(a, client.Config{Params: p, LinkAddr: 3, OwnAddr: 1, RetryInterval: 50 * time.Millisecond,
		TestInterval: time.Hour, RequestTimeout: 10 * time.Second, AbandonTimeout: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	if err := c.WaitUp(ctx); err != nil {
		t.Fatal(err)
	}
	cmd := asdu.SingleCommand{IOA: 700, Value: true}
	end.mute.Store(true)
	err = c.Command(ctx, ca, cmd)
	end.mute.Store(false)
	t.Logf("first command: %v (station took %d)", err, taken.Load())
	if err == nil || taken.Load() != 1 {
		t.Fatalf("first command: %v, station took %d; want an error after the station took it", err, taken.Load())
	}
	if err := c.WaitUp(ctx); err != nil {
		t.Fatal(err)
	}
	err = c.Command(ctx, ca, cmd)
	t.Logf("second command: %v (station took %d)", err, taken.Load())
	if !errors.Is(err, telecontrol.ErrBusy) || !errors.Is(err, telecontrol.ErrPending) {
		t.Errorf("second command: %v, want ErrBusy and ErrPending while the transmitted first one is held", err)
	}
}
