// SPDX-License-Identifier: MIT

package server_test

import (
	"context"
	"errors"
	"net"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"
	"github.com/otfabric/go-iec60870-5/iec101"
	"github.com/otfabric/go-iec60870-5/iec101/client"
	"github.com/otfabric/go-iec60870-5/iec101/server"
	"github.com/otfabric/go-iec60870-5/telecontrol"
)

const stationCA asdu.CommonAddr = 5

// outcomes records what OnRequest is told.
type outcomes struct {
	mu  sync.Mutex
	evs []server.RequestEvent
}

func (o *outcomes) add(ev server.RequestEvent) { o.mu.Lock(); o.evs = append(o.evs, ev); o.mu.Unlock() }

func (o *outcomes) of(out server.Outcome) []server.RequestEvent {
	o.mu.Lock()
	defer o.mu.Unlock()
	var r []server.RequestEvent
	for _, ev := range o.evs {
		if ev.Outcome == out {
			r = append(r, ev)
		}
	}
	return r
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// rig starts a balanced server with cfg and a client connected to it.
func rig(t *testing.T, cfg server.Config) (*server.Server, *client.Client) {
	t.Helper()
	return rigMode(t, iec101.ModeBalanced, cfg)
}

// rigMode starts a server with cfg in transmission mode m and a client
// connected to it.
func rigMode(t *testing.T, m iec101.Mode, cfg server.Config) (*server.Server, *client.Client) {
	t.Helper()
	p := iec101.DefaultParams()
	p.Mode = m
	p.Link.Timeout = 100 * time.Millisecond
	a, b := net.Pipe()
	cfg.Params, cfg.LinkAddr, cfg.Remote, cfg.CommonAddr, cfg.NoEndOfInit = p, 3, 1, stationCA, true
	cfg.RetryInterval = 10 * time.Millisecond
	s, err := server.New(b, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	c, err := client.New(a, client.Config{Params: p, LinkAddr: 3, OwnAddr: 1, RetryInterval: 10 * time.Millisecond, PollInterval: 5 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.WaitUp(ctx); err != nil {
		t.Fatal(err)
	}
	return s, c
}

func confirm(s *server.Server, a *asdu.ASDU) { _ = s.Confirm(a) }

// send sends a, again while the station refuses user data because its
// input is full (NACK with DFC), and reports whether it was taken.
func send(c *client.Client, a *asdu.ASDU) bool {
	for range 500 {
		if err := c.Send(context.Background(), a); err == nil {
			return true
		}
		time.Sleep(2 * time.Millisecond)
	}
	return false
}

func negativeCause(t *testing.T, err error) asdu.Cause {
	t.Helper()
	var neg *telecontrol.NegativeError
	if !errors.As(err, &neg) {
		t.Fatalf("error = %v, want *telecontrol.NegativeError", err)
	}
	return neg.ASDU.Cause
}

// A refusing Authorizer is asked for every type identification the codec
// decodes and every cause of transmission, in unbalanced and in balanced
// transmission, the file transfer included, and nothing reaches the
// Handler (SEC-R02).
func TestAuthorizerRefuseAllSweep(t *testing.T) {
	for _, m := range []iec101.Mode{iec101.ModeUnbalanced, iec101.ModeBalanced} {
		t.Run(m.String(), func(t *testing.T) { sweep(t, m) })
	}
}

func sweep(t *testing.T, m iec101.Mode) {
	var calls, asked atomic.Int32
	var o outcomes
	var mu sync.Mutex
	types := map[asdu.TypeID]bool{}
	_, c := rigMode(t, m, server.Config{
		Handler: server.HandlerFunc(func(*server.Server, *asdu.ASDU) { calls.Add(1) }),
		Authorizer: func(_ context.Context, r server.Request) error {
			asked.Add(1)
			mu.Lock()
			types[r.ASDU.Type] = true
			mu.Unlock()
			return &server.Refusal{Silent: true}
		},
		OnRequest: o.add,
	})
	params := iec101.DefaultParams().ASDU
	sent := 0
	for t8 := range 256 {
		typ := asdu.TypeID(t8) // every type: the station hands on whatever decodes
		var req *asdu.ASDU
		for n := 1; n <= 64 && req == nil; n++ {
			a := &asdu.ASDU{Type: typ, Cause: asdu.CauseActivation, CommonAddr: stationCA, Raw: make([]byte, n), RawCount: 1}
			if raw, err := a.Encode(params); err == nil {
				if d, err := asdu.Decode(raw, params); err == nil && d.Len() == 1 {
					req = d
				}
			}
		}
		if req == nil {
			continue
		}
		for cause := range asdu.Cause(64) {
			r := *req
			r.Cause = cause
			if send(c, &r) {
				sent++
			}
		}
	}
	if sent < 20*60 {
		t.Fatalf("swept %d ASDUs", sent)
	}
	eventually(t, "every ASDU decided", func() bool { return int(asked.Load()) == sent })
	eventually(t, "every refusal observed", func() bool { return len(o.of(server.OutcomeRefused)) == sent })
	if n := calls.Load(); n != 0 {
		t.Fatalf("handler called %d times", n)
	}
	if got := len(o.of(server.OutcomeRefused)); got != sent {
		t.Fatalf("%d refusals observed, want %d", got, sent)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, typ := range []asdu.TypeID{asdu.C_SC_NA_1, asdu.C_IC_NA_1, asdu.C_CS_NA_1, asdu.C_RP_NA_1, asdu.F_SC_NA_1, asdu.F_AF_NA_1, asdu.F_SG_NA_1} {
		if !types[typ] {
			t.Errorf("%s not asked", typ)
		}
	}
}

// Refusals are answered as Refusal selects; a decision that panics
// refuses that request only; an allowed one is handled and observed with
// its sequence number.
func TestAuthorizerDecisions(t *testing.T) {
	var calls, n atomic.Int32
	var o outcomes
	_, c := rig(t, server.Config{
		Handler: server.HandlerFunc(func(s *server.Server, a *asdu.ASDU) { calls.Add(1); confirm(s, a) }),
		Authorizer: func(_ context.Context, req server.Request) error {
			req.ASDU.CommonAddr = 99 // a copy: changes nothing
			switch n.Add(1) {
			case 1, 2:
				return errors.New("no")
			case 3:
				return &server.Refusal{Cause: asdu.CauseUnknownIOA}
			case 4:
				panic("boom")
			}
			return nil
		},
		OnRequest: o.add,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := asdu.SingleCommand{IOA: 1}
	if got := negativeCause(t, c.Command(ctx, stationCA, cmd)); got != asdu.CauseActivationCon {
		t.Errorf("default refusal: %s", got)
	}
	if got := negativeCause(t, c.Deactivate(ctx, stationCA, cmd)); got != asdu.CauseDeactivationCon {
		t.Errorf("default refusal of a deactivation: %s", got)
	}
	if got := negativeCause(t, c.Command(ctx, stationCA, cmd)); got != asdu.CauseUnknownIOA {
		t.Errorf("Refusal.Cause: %s", got)
	}
	if got := negativeCause(t, c.Command(ctx, stationCA, cmd)); got != asdu.CauseActivationCon {
		t.Errorf("panic: %s", got)
	}
	if calls.Load() != 0 {
		t.Fatal("refused requests handled")
	}
	if err := c.Command(ctx, stationCA, cmd); err != nil {
		t.Fatalf("allowed: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatal("allowed request not handled")
	}
	if got := o.of(server.OutcomeFailed); len(got) != 1 || got[0].Seq != 4 {
		t.Fatalf("failed %+v", got)
	}
	if got := o.of(server.OutcomeAllowed); len(got) != 1 || got[0].Seq != 5 || got[0].CommonAddr != stationCA || got[0].IOA != 1 {
		t.Fatalf("allowed %+v", got)
	}
	for _, r := range []*server.Refusal{{}, {Silent: true}, {Cause: asdu.CauseUnknownIOA}} {
		if r.Error() == "" {
			t.Error("empty Refusal text")
		}
	}
	for out := range server.Outcome(9) {
		if out.String() == "" {
			t.Errorf("outcome %d has no name", out)
		}
	}
}

// A decision that returns nil after the server was closed has refused:
// nothing is handled.
func TestAuthorizerLateAllowRefuses(t *testing.T) {
	var calls atomic.Int32
	var o outcomes
	entered := make(chan struct{})
	s, c := rig(t, server.Config{
		Handler: server.HandlerFunc(func(*server.Server, *asdu.ASDU) { calls.Add(1) }),
		Authorizer: func(ctx context.Context, _ server.Request) error {
			close(entered)
			<-ctx.Done()
			return nil
		},
		OnRequest: o.add,
	})
	go func() {
		_ = c.Send(context.Background(), asdu.New(asdu.CauseActivation, stationCA, asdu.SingleCommand{IOA: 1}))
	}()
	<-entered
	if err := s.Close(); err != nil {
		t.Logf("Close: %v", err)
	}
	eventually(t, "ended decision", func() bool { return len(o.of(server.OutcomeEnded)) == 1 })
	if ev := o.of(server.OutcomeEnded)[0]; !errors.Is(ev.Err, iec101.ErrDecisionEnded) {
		t.Fatalf("ended with %v", ev.Err)
	}
	if calls.Load() != 0 {
		t.Fatal("handled after a late allow")
	}
}

// A Handler or Authorizer that ends its goroutine stops the station with
// ErrCallbackExited instead of leaving it without a handler.
func TestCallbackGoexitStopsStation(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  server.Config
	}{
		{"Handler", server.Config{Handler: server.HandlerFunc(func(*server.Server, *asdu.ASDU) { runtime.Goexit() })}},
		{"Authorizer", server.Config{Authorizer: func(context.Context, server.Request) error { runtime.Goexit(); return nil }}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var o outcomes
			tc.cfg.OnRequest = o.add
			s, c := rig(t, tc.cfg)
			_ = c.Send(context.Background(), asdu.New(asdu.CauseActivation, stationCA, asdu.SingleCommand{IOA: 1}))
			select {
			case <-s.Done():
			case <-time.After(5 * time.Second):
				t.Fatal("station not stopped")
			}
			if err := s.Err(); !errors.Is(err, iec101.ErrCallbackExited) {
				t.Fatalf("Err = %v", err)
			}
			if tc.name == "Authorizer" && len(o.of(server.OutcomeFailed)) != 1 {
				t.Fatal("failed decision not observed")
			}
		})
	}
}

// Without an Authorizer every request is observed as passed; an
// undecodable one as undecodable; an observer that panics changes nothing.
func TestOnRequestFacts(t *testing.T) {
	var o outcomes
	var n atomic.Int32
	_, c := rig(t, server.Config{
		Handler: server.HandlerFunc(confirm),
		OnRequest: func(ev server.RequestEvent) {
			o.add(ev)
			if n.Add(1) == 1 {
				panic("boom")
			}
		},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for range 2 {
		if err := c.Command(ctx, stationCA, asdu.SingleCommand{IOA: 7}); err != nil {
			t.Fatal(err)
		}
	}
	if got := o.of(server.OutcomePassed); len(got) != 2 || got[1].Seq != 2 || got[1].IOA != 7 {
		t.Fatalf("passed %+v", got)
	}
	bad := &asdu.ASDU{Type: asdu.C_SC_NA_1, Cause: asdu.CauseActivation, CommonAddr: stationCA, Raw: make([]byte, 9), RawCount: 1}
	if err := c.Send(ctx, bad); err != nil {
		t.Skipf("the client does not send a malformed ASDU: %v", err)
	}
	eventually(t, "undecodable", func() bool { return len(o.of(server.OutcomeUndecodable)) == 1 })
	if ev := o.of(server.OutcomeUndecodable)[0]; ev.Err == nil || ev.Seq != 0 {
		t.Fatalf("undecodable %+v", ev)
	}
}

// A refused request whose cause is neither activation nor deactivation (a
// read) is mirrored with the cause received.
func TestAuthorizerRefusesRead(t *testing.T) {
	var o outcomes
	_, c := rig(t, server.Config{
		Handler:    server.HandlerFunc(confirm),
		Authorizer: func(context.Context, server.Request) error { return errors.New("no") },
		OnRequest:  o.add,
	})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := c.Read(ctx, stationCA, 1); err == nil {
		t.Fatal("refused read answered")
	}
	if got := o.of(server.OutcomeRefused); len(got) != 1 || got[0].Type != asdu.C_RD_NA_1 {
		t.Fatalf("refused %+v", got)
	}
}

// OnState that ends the balanced supervisor's goroutine stops the station.
func TestOnStateGoexitStopsBalancedStation(t *testing.T) {
	p := iec101.DefaultParams()
	p.Mode = iec101.ModeBalanced
	p.Link.Timeout = 100 * time.Millisecond
	a, b := net.Pipe()
	s, err := server.New(b, server.Config{Params: p, LinkAddr: 3, Remote: 1, CommonAddr: stationCA, NoEndOfInit: true,
		RetryInterval: 10 * time.Millisecond,
		OnState: func(st iec101.State, _ error) {
			if st == iec101.StateUp {
				runtime.Goexit()
			}
		}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	c, err := client.New(a, client.Config{Params: p, LinkAddr: 3, OwnAddr: 1, RetryInterval: 10 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	select {
	case <-s.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("station not stopped")
	}
	if err := s.Err(); !errors.Is(err, iec101.ErrCallbackExited) {
		t.Fatalf("Err = %v", err)
	}
}

// panicUnwrap is an Authorizer's error whose Unwrap panics.
type panicUnwrap struct{}

func (panicUnwrap) Error() string { return "refused" }
func (panicUnwrap) Unwrap() error { panic("unwrap broke") }

// cycleErr is an Authorizer's error that unwraps to itself.
type cycleErr struct{}

func (e *cycleErr) Error() string { return "refused" }
func (e *cycleErr) Unwrap() error { return e }

// An Authorizer's error is application code too: one whose Unwrap panics
// or unwraps to itself refuses its request with the default answer, and
// the station goes on.
func TestAuthorizerErrorThatDoesNotUnwrap(t *testing.T) {
	var n atomic.Int32
	_, c := rig(t, server.Config{
		Handler: server.HandlerFunc(func(s *server.Server, a *asdu.ASDU) { confirm(s, a) }),
		Authorizer: func(context.Context, server.Request) error {
			switch n.Add(1) {
			case 1:
				return panicUnwrap{}
			case 2:
				return &cycleErr{}
			}
			return nil
		},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := asdu.SingleCommand{IOA: 1}
	for _, what := range []string{"Unwrap panics", "Unwrap cycle"} {
		if got := negativeCause(t, c.Command(ctx, stationCA, cmd)); got != asdu.CauseActivationCon {
			t.Errorf("%s: %s", what, got)
		}
	}
	if err := c.Command(ctx, stationCA, cmd); err != nil {
		t.Fatalf("allowed: %v", err)
	}
}
