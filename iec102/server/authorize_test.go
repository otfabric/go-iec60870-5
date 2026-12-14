// SPDX-License-Identifier: MIT

package server

import (
	"context"
	"errors"
	"net"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-iec60870-5/iec102"
)

// outcomes records what OnRequest is told.
type outcomes struct {
	mu  sync.Mutex
	evs []RequestEvent
}

func (o *outcomes) add(ev RequestEvent) { o.mu.Lock(); o.evs = append(o.evs, ev); o.mu.Unlock() }

func (o *outcomes) all() []RequestEvent {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]RequestEvent(nil), o.evs...)
}

func (o *outcomes) count(out Outcome) int {
	n := 0
	for _, ev := range o.all() {
		if ev.Outcome == out {
			n++
		}
	}
	return n
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// bare starts a server whose link nobody drives: the test hands it user
// data and takes the class 2 queue itself, as the link procedures do.
func bare(t *testing.T, cfg Config) *Server {
	t.Helper()
	a, b := net.Pipe()
	s, err := New(b, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close(); _ = a.Close() })
	return s
}

// feed hands raw to the server as received user data, waiting while its
// input is full.
func feed(t *testing.T, s *Server, raw []byte) {
	t.Helper()
	eventually(t, "room in the input", func() bool { return (*linkUser)(s).UserData(raw, false) })
}

func encode(t *testing.T, a *iec102.ASDU) []byte {
	t.Helper()
	raw, err := a.Encode(iec102.Params{})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func readReq(cause iec102.Cause, typ iec102.TypeID) *iec102.ASDU {
	return iec102.New(cause, 0, 0, iec102.Read{T: typ})
}

// A refusing Authorizer is asked for every type identification and every
// cause of transmission that decodes, and nothing is served: no answer is
// queued and neither the Handler nor the Clock runs (SEC-R02).
func TestAuthorizerRefuseAllSweep(t *testing.T) {
	var asked, handled atomic.Int32
	var o outcomes
	s := bare(t, Config{
		Handler:    HandlerFunc(func(*Server, *iec102.ASDU) { handled.Add(1) }),
		Clock:      func() time.Time { handled.Add(1); return time.Now() },
		Authorizer: func(context.Context, Request) error { asked.Add(1); return &Refusal{Silent: true} },
		OnRequest:  o.add,
	})
	s.Store().AddPeriod(1, iec102.IntegratedTotals{T: iec102.M_IT_TK_2, Totals: []iec102.IntegratedTotal{{Addr: 1}}})
	types := map[iec102.TypeID]bool{}
	sent := 0
	for t8 := range 256 {
		var raw []byte
		for n := 0; n <= 40 && raw == nil; n++ {
			r := encode(t, iec102.New(iec102.CauseActivation, 0, 1, iec102.Raw{Data: make([]byte, n)}))
			r[0] = byte(t8)
			if _, err := iec102.Decode(r, iec102.Params{}); err == nil {
				raw = r
			}
		}
		if raw == nil {
			continue
		}
		types[iec102.TypeID(t8)] = true
		for cause := range 64 {
			r := append([]byte(nil), raw...)
			r[2] = byte(cause)
			if _, err := iec102.Decode(r, iec102.Params{}); err != nil {
				continue
			}
			feed(t, s, r)
			sent++
		}
	}
	for _, typ := range []iec102.TypeID{iec102.C_RD_NA_2, iec102.C_TI_NA_2, iec102.C_CI_NA_2, iec102.C_CI_NU_2, iec102.C_SP_NA_2, iec102.C_SP_NB_2} {
		if !types[typ] {
			t.Errorf("%s not swept", typ)
		}
	}
	eventually(t, "every ASDU decided", func() bool { return int(asked.Load()) == sent })
	eventually(t, "every refusal observed", func() bool { return o.count(OutcomeRefused) == sent })
	if n := handled.Load(); n != 0 {
		t.Fatalf("Handler or Clock called %d times", n)
	}
	if got := poll(t, s); len(got) != 0 {
		t.Fatalf("%d answers queued, want none", len(got))
	}
	if got := o.count(OutcomeRefused); got != sent {
		t.Fatalf("%d refusals observed, want %d", got, sent)
	}
}

// Refusals are answered as Refusal selects or with the default negative
// confirmation; a decision that panics refuses that request only; an
// allowed one is served.
func TestAuthorizerDecisions(t *testing.T) {
	var n atomic.Int32
	s := bare(t, Config{
		ProductSpec: iec102.ProductSpec{Manufacturer: 7},
		Authorizer: func(_ context.Context, r Request) error {
			switch n.Add(1) {
			case 1, 2, 3:
				return errors.New("no")
			case 4:
				return &Refusal{Cause: iec102.CauseUnknownType}
			case 5:
				panic("authorizer broke")
			}
			return nil
		},
	})
	reqs := []*iec102.ASDU{
		readReq(iec102.CauseActivation, iec102.C_RD_NA_2),
		readReq(iec102.CauseDeactivation, iec102.C_RD_NA_2),
		readReq(iec102.CauseRequest|iec102.CauseTest, iec102.C_RD_NA_2),
		readReq(iec102.CauseActivation, iec102.C_RD_NA_2),
		readReq(iec102.CauseActivation, iec102.C_RD_NA_2),
		readReq(iec102.CauseActivation, iec102.C_RD_NA_2),
	}
	for _, r := range reqs {
		feed(t, s, encode(t, r))
	}
	var got []*iec102.ASDU
	eventually(t, "six answers", func() bool { got = append(got, poll(t, s)...); return len(got) == 6 })
	want := []iec102.Cause{
		iec102.CauseActivationCon | iec102.CauseNegative,
		iec102.CauseDeactivationCon | iec102.CauseNegative,
		iec102.CauseRequest | iec102.CauseNegative | iec102.CauseTest,
		iec102.CauseUnknownType,
		iec102.CauseActivationCon | iec102.CauseNegative,
		iec102.CauseRequest,
	}
	for i, a := range got {
		if a.Cause != want[i] {
			t.Errorf("answer %d: cause %s, want %s", i, a.Cause, want[i])
		}
	}
	if ps, ok := got[5].Body.(iec102.ProductSpec); !ok || ps.Manufacturer != 7 {
		t.Errorf("allowed request answered with %v", got[5])
	}
	select {
	case <-s.Done():
		t.Fatal("a panicking decision stopped the server")
	default:
	}
}

// A decision that allows after the server stopped has refused, whether it
// closed the server itself or the server was closed while it ran.
func TestAuthorizerLateAllowRefuses(t *testing.T) {
	t.Run("closes the server", func(t *testing.T) {
		var o outcomes
		var served atomic.Bool
		var s *Server
		s = bare(t, Config{
			Handler:    HandlerFunc(func(*Server, *iec102.ASDU) { served.Store(true) }),
			Authorizer: func(context.Context, Request) error { _ = s.Close(); return nil },
			OnRequest:  o.add,
		})
		feed(t, s, privateASDU(t))
		eventually(t, "the server to stop", func() bool { return o.count(OutcomeEnded) == 1 })
		if served.Load() {
			t.Fatal("handled after the decision ended")
		}
		if ev := o.all()[0]; !errors.Is(ev.Err, iec102.ErrDecisionEnded) || ev.Seq != 1 {
			t.Fatalf("event %+v", ev)
		}
	})
	t.Run("closed while deciding", func(t *testing.T) {
		var o outcomes
		var served atomic.Bool
		entered := make(chan struct{})
		s := bare(t, Config{
			Handler: HandlerFunc(func(*Server, *iec102.ASDU) { served.Store(true) }),
			Authorizer: func(ctx context.Context, _ Request) error {
				close(entered)
				<-ctx.Done()
				return nil
			},
			OnRequest: o.add,
		})
		feed(t, s, privateASDU(t))
		<-entered
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		if served.Load() || o.count(OutcomeEnded) != 1 {
			t.Fatalf("served %v, outcomes %+v", served.Load(), o.all())
		}
	})
}

func privateASDU(t *testing.T) []byte {
	t.Helper()
	raw := encode(t, iec102.New(iec102.CauseActivation, 0, 0, iec102.Raw{Data: []byte{1}}))
	raw[0] = 200
	return raw
}

// A callback on the goroutine that serves the requests (the Authorizer,
// the Handler, the Clock or SystemTime, and OnState for StateUp) that ends it with
// runtime.Goexit stops the server with ErrCallbackExited. Before, OnState
// ran on the link's reader and ended the link with link.ErrCallbackExited.
func TestCallbackGoexitStopsServer(t *testing.T) {
	cases := []struct {
		name string
		cfg  Config
		req  []byte
	}{
		{"Authorizer", Config{Authorizer: func(context.Context, Request) error { runtime.Goexit(); return nil }}, privateASDU(t)},
		{"Handler", Config{Handler: HandlerFunc(func(*Server, *iec102.ASDU) { runtime.Goexit() })}, privateASDU(t)},
		{"Clock", Config{Clock: func() time.Time { runtime.Goexit(); return time.Time{} }}, encode(t, readReq(iec102.CauseRequest, iec102.C_TI_NA_2))},
		{"SystemTime", Config{SystemTime: func() iec102.TimeB { runtime.Goexit(); return iec102.TimeB{} }}, encode(t, readReq(iec102.CauseRequest, iec102.C_TI_NA_2))},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var o outcomes
			c.cfg.OnRequest = o.add
			s := bare(t, c.cfg)
			feed(t, s, c.req)
			select {
			case <-s.Done():
			case <-time.After(10 * time.Second):
				t.Fatal("the server did not stop")
			}
			if err := s.Err(); !errors.Is(err, iec102.ErrCallbackExited) || !errors.Is(err, iec102.ErrClosed) {
				t.Fatalf("Err = %v", err)
			}
			if c.name == "Authorizer" && o.count(OutcomeFailed) != 1 {
				t.Fatalf("outcomes %+v", o.all())
			}
		})
	}
	t.Run("OnState", func(t *testing.T) {
		srv, pri, _ := run(t, Config{OnState: func(st iec102.State, _ error) {
			if st == iec102.StateUp {
				runtime.Goexit()
			}
		}}, func(*Server) {}, nil)
		select {
		case <-srv.Done():
		case <-time.After(10 * time.Second):
			t.Fatal("the server did not stop")
		}
		if err := srv.Err(); !errors.Is(err, iec102.ErrCallbackExited) || !errors.Is(err, iec102.ErrClosed) {
			t.Fatalf("Err = %v", err)
		}
		_ = srv.Close()
		_ = pri.Close()
	})
}

// OnRequest is told every outcome with its sequence number; one that
// panics changes nothing.
func TestOnRequestFacts(t *testing.T) {
	var o outcomes
	panicky := true
	s := bare(t, Config{
		CommonAddr: 0,
		OnRequest: func(ev RequestEvent) {
			o.add(ev)
			if panicky {
				panic("observer broke")
			}
		},
	})
	feed(t, s, []byte{0xFF}) // does not decode
	other := readReq(iec102.CauseActivation, iec102.C_RD_NA_2)
	other.CommonAddr = 9
	feed(t, s, encode(t, other))
	feed(t, s, encode(t, readReq(iec102.CauseActivation, iec102.C_RD_NA_2)))
	eventually(t, "three facts", func() bool { return len(o.all()) == 3 })
	evs := o.all()
	if evs[0].Outcome != OutcomeUndecodable || evs[0].Err == nil || evs[0].Seq != 0 {
		t.Errorf("undecodable: %+v", evs[0])
	}
	if evs[1].Outcome != OutcomeUnknownCommonAddr || evs[1].CommonAddr != 9 || evs[1].Seq != 1 {
		t.Errorf("other address: %+v", evs[1])
	}
	if evs[2].Outcome != OutcomePassed || evs[2].Type != iec102.C_RD_NA_2 || evs[2].Seq != 2 {
		t.Errorf("passed: %+v", evs[2])
	}
	var got []*iec102.ASDU
	eventually(t, "two answers", func() bool { got = append(got, poll(t, s)...); return len(got) == 2 })
	if got[0].Cause != iec102.CauseUnknownRecordAddr || got[1].Cause != iec102.CauseRequest {
		t.Errorf("answers %v %v", got[0], got[1])
	}
}

// The request the Authorizer is given is a copy: changing it changes
// nothing the server serves.
func TestRequestIsACopy(t *testing.T) {
	var n atomic.Int32
	s := bare(t, Config{
		ProductSpec: iec102.ProductSpec{Manufacturer: 7},
		Authorizer: func(_ context.Context, r Request) error {
			n.Add(1)
			r.ASDU.CommonAddr = 9
			r.ASDU.Body = iec102.Read{T: iec102.C_TI_NA_2}
			return nil
		},
	})
	feed(t, s, encode(t, readReq(iec102.CauseActivation, iec102.C_RD_NA_2)))
	var got []*iec102.ASDU
	eventually(t, "the answer", func() bool { got = append(got, poll(t, s)...); return len(got) == 1 })
	if _, ok := got[0].Body.(iec102.ProductSpec); !ok || got[0].CommonAddr != 0 {
		t.Fatalf("answer %v", got[0])
	}
}

// Without an Authorizer and OnRequest the decision allocates nothing
// (OBS-R02: cheap when unset).
func TestDecisionAllocationsUnset(t *testing.T) {
	s := bare(t, Config{})
	raw := encode(t, readReq(iec102.CauseActivation, iec102.C_RD_NA_2))
	a, err := iec102.Decode(raw, iec102.Params{})
	if err != nil {
		t.Fatal(err)
	}
	if n := testing.AllocsPerRun(100, func() { s.decide(1, raw, a) }); n != 0 {
		t.Fatalf("%v allocations, want 0", n)
	}
}

func TestOutcomeAndRefusalNames(t *testing.T) {
	for o := Outcome(0); o <= OutcomeEnded+1; o++ {
		if o.String() == "" {
			t.Errorf("Outcome(%d) has no name", o)
		}
	}
	if Outcome(99).String() != "unknown" {
		t.Error("Outcome(99)")
	}
	for _, r := range []*Refusal{{}, {Silent: true}, {Cause: iec102.CauseNoRecord}} {
		if r.Error() == "" {
			t.Errorf("%+v has no text", r)
		}
	}
}

// A request whose octets do not decode again is decided on the decoded
// ASDU itself.
func TestAuthorizerWithoutOctets(t *testing.T) {
	s := bare(t, Config{})
	a := readReq(iec102.CauseActivation, iec102.C_RD_NA_2)
	var got *iec102.ASDU
	if !s.authorize(func(_ context.Context, r Request) error { got = r.ASDU; return nil }, 1, nil, a) || got != a {
		t.Fatalf("decided on %v", got)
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
	s := bare(t, Config{
		ProductSpec: iec102.ProductSpec{Manufacturer: 7},
		Authorizer: func(context.Context, Request) error {
			switch n.Add(1) {
			case 1:
				return panicUnwrap{}
			case 2:
				return &cycleErr{}
			}
			return nil
		},
	})
	for range 3 {
		feed(t, s, encode(t, readReq(iec102.CauseActivation, iec102.C_RD_NA_2)))
	}
	var got []*iec102.ASDU
	eventually(t, "three answers", func() bool { got = append(got, poll(t, s)...); return len(got) == 3 })
	want := []iec102.Cause{
		iec102.CauseActivationCon | iec102.CauseNegative,
		iec102.CauseActivationCon | iec102.CauseNegative,
		iec102.CauseRequest, // allowed: the product specification
	}
	for i, a := range got {
		if a.Cause != want[i] {
			t.Errorf("answer %d: cause %s, want %s", i, a.Cause, want[i])
		}
	}
}
