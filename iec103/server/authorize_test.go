// SPDX-License-Identifier: MIT

package server

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-iec60870-5/cp"
	"github.com/otfabric/go-iec60870-5/iec103"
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

// feed hands raw to the server as the link delivers user data, waiting
// while the server is busy.
func feed(t *testing.T, s *Server, raw []byte, broadcast bool) {
	t.Helper()
	eventually(t, "room in the input", func() bool { return secondaryUser{s}.UserData(raw, broadcast) })
}

func enc(t *testing.T, a *iec103.ASDU) []byte {
	t.Helper()
	b, err := a.Encode()
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// class1All takes every class 1 ASDU queued.
func class1All(t *testing.T, s *Server) []*iec103.ASDU {
	t.Helper()
	var out []*iec103.ASDU
	for {
		raw := secondaryUser{s}.Class1()
		if raw == nil {
			return out
		}
		a, err := iec103.Decode(raw)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, a)
	}
}

var (
	gcmd  = iec103.New(iec103.CauseGeneralCommand, 3, 128, 16, iec103.GeneralCommand{DCO: iec103.DPIOn, RII: 2})
	gi    = iec103.New(iec103.CauseGI, 3, iec103.FunGlobal, iec103.InfGIEnd, iec103.GIInit{SCN: 1})
	gread = iec103.New(iec103.CauseGenericRead, 3, iec103.FunGeneric, iec103.InfReadHeadings, iec103.GenericCommand{RII: 5})
	gwrit = iec103.New(iec103.CauseGenericWrite, 3, iec103.FunGeneric, iec103.InfWriteConfirm, iec103.GenericData{RII: 6})
	dlist = iec103.New(iec103.CauseDisturbanceData, 3, 128, 0, iec103.DisturbanceOrder{TOO: iec103.TOORequestList})
)

func timeSync() *iec103.ASDU {
	return iec103.New(iec103.CauseTimeSync, 3, iec103.FunGlobal, iec103.InfTimeSync, iec103.TimeSync{Time: cp.At(time.Now())})
}

// drainStart takes the identification the server queues after its start.
func drainStart(t *testing.T, s *Server) {
	t.Helper()
	_ = class1All(t, s)
}

// A refusing Authorizer is asked for every type identification and every
// cause of transmission that decodes in control direction, and nothing is
// acted on: neither the Handler, OnTimeSync nor the DisturbanceSource
// runs, the clock is not set and nothing is answered (SEC-R02).
func TestAuthorizerRefuseAllSweep(t *testing.T) {
	var asked, acted atomic.Int32
	var o outcomes
	s := newServer(t, Config{
		Handler:      HandlerFunc(func(*Server, *iec103.ASDU) { acted.Add(1) }),
		OnTimeSync:   func(time.Time, bool) { acted.Add(1) },
		Disturbances: source{f: func() { acted.Add(1) }},
		Authorizer:   func(context.Context, Request) error { asked.Add(1); return &Refusal{Silent: true} },
		OnRequest:    o.add,
	})
	drainStart(t, s)
	samples := []*iec103.ASDU{gcmd, gi, gread, gwrit, dlist, timeSync()}
	types := map[iec103.TypeID]bool{}
	sent := 0
	for t8 := range 256 {
		for _, base := range samples {
			raw := enc(t, base)
			raw[0] = byte(t8)
			for cause := range 64 {
				r := append([]byte(nil), raw...)
				r[2] = byte(cause)
				if _, err := iec103.DecodeIn(r, nil); err != nil {
					continue
				}
				types[iec103.TypeID(t8)] = true
				feed(t, s, r, cause%2 == 0)
				sent++
			}
		}
	}
	for _, a := range samples {
		if !types[a.Type] {
			t.Errorf("type %s not swept", a.Type)
		}
	}
	if sent < 1000 {
		t.Fatalf("swept %d ASDUs", sent)
	}
	eventually(t, "every ASDU decided", func() bool { return int(asked.Load()) == sent })
	eventually(t, "every refusal observed", func() bool { return o.count(OutcomeRefused) == sent })
	if n := acted.Load(); n != 0 {
		t.Fatalf("callbacks ran %d times", n)
	}
	if got := class1All(t, s); len(got) != 0 {
		t.Fatalf("%d answers queued, want none", len(got))
	}
	if got := o.count(OutcomeRefused); got != sent {
		t.Fatalf("%d refusals observed, want %d", got, sent)
	}
	s.mu.Lock()
	synced := !s.synced.IsZero()
	s.mu.Unlock()
	if synced {
		t.Fatal("a refused time synchronization set the clock")
	}
}

// A refused request is answered as the standard answers one the
// equipment does not carry out; a panicking decision refuses that request
// only; an allowed one is acted on.
func TestAuthorizerDecisions(t *testing.T) {
	var handled atomic.Int32
	var n atomic.Int32
	s := newServer(t, Config{
		Handler: HandlerFunc(func(s *Server, a *iec103.ASDU) {
			handled.Add(1)
			if _, ok := a.Body.(iec103.GeneralCommand); ok {
				_ = s.AckCommand(a, true)
			}
		}),
		Authorizer: func(context.Context, Request) error {
			switch n.Add(1) {
			case 1, 2, 3, 4:
				return errors.New("no")
			case 5:
				panic("authorizer broke")
			}
			return nil
		},
	})
	drainStart(t, s)
	for _, a := range []*iec103.ASDU{gcmd, gwrit, gread, gi, gcmd, gcmd} {
		feed(t, s, enc(t, a), false)
	}
	var got []*iec103.ASDU
	eventually(t, "five answers", func() bool { got = append(got, class1All(t, s)...); return len(got) == 5 })
	want := []iec103.Cause{iec103.CauseCommandNack, iec103.CauseGenericWriteNack, iec103.CauseGenericReadInvalid, iec103.CauseCommandNack, iec103.CauseCommandAck}
	for i, a := range got {
		if a.Cause != want[i] {
			t.Errorf("answer %d: %s, want cause %s", i, a, want[i])
		}
	}
	if handled.Load() != 1 {
		t.Fatalf("handled %d, want 1", handled.Load())
	}
	select {
	case <-s.Done():
		t.Fatal("a panicking decision stopped the server")
	default:
	}
}

// A decision that allows after the server stopped has refused: the time
// synchronization is not applied.
func TestAuthorizerLateAllowRefuses(t *testing.T) {
	var o outcomes
	var s *Server
	s = newServer(t, Config{
		OnTimeSync: func(time.Time, bool) { t.Error("time applied after the decision ended") },
		Authorizer: func(context.Context, Request) error { _ = s.Close(); return nil },
		OnRequest:  o.add,
	})
	feed(t, s, enc(t, timeSync()), true)
	eventually(t, "the decision to end", func() bool { return o.count(OutcomeEnded) == 1 })
	if ev := o.all()[0]; !errors.Is(ev.Err, iec103.ErrDecisionEnded) || ev.Seq != 1 || !ev.Broadcast {
		t.Fatalf("event %+v", ev)
	}
}

// A decision that blocks is ended by Close and has refused.
func TestAuthorizerClosedWhileDeciding(t *testing.T) {
	var o outcomes
	entered := make(chan struct{})
	s := newServer(t, Config{
		Handler: HandlerFunc(func(*Server, *iec103.ASDU) { t.Error("handled after the decision ended") }),
		Authorizer: func(ctx context.Context, _ Request) error {
			close(entered)
			<-ctx.Done()
			return nil
		},
		OnRequest: o.add,
	})
	feed(t, s, enc(t, gi), false)
	<-entered
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if o.count(OutcomeEnded) != 1 {
		t.Fatalf("outcomes %+v", o.all())
	}
}

// A callback on the handler goroutine (OnState for StateUp included) that
// ends it with runtime.Goexit stops the server with ErrCallbackExited.
// Before, OnState ran on the link's reader and ended the link with
// link.ErrCallbackExited.
func TestCallbackGoexitStopsServer(t *testing.T) {
	exit := func() { runtime.Goexit() }
	cases := []struct {
		name string
		cfg  Config
		in   *iec103.ASDU
	}{
		{"Authorizer", Config{Authorizer: func(context.Context, Request) error { exit(); return nil }}, gi},
		{"Handler", Config{Handler: HandlerFunc(func(*Server, *iec103.ASDU) { exit() })}, gi},
		{"OnTimeSync", Config{OnTimeSync: func(time.Time, bool) { exit() }}, timeSync()},
		{"DisturbanceSource", Config{Disturbances: source{f: exit}}, dlist},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var o outcomes
			c.cfg.OnRequest = o.add
			s := newServer(t, c.cfg)
			feed(t, s, enc(t, c.in), false)
			select {
			case <-s.Done():
			case <-time.After(10 * time.Second):
				t.Fatal("the server did not stop")
			}
			if err := s.Err(); !errors.Is(err, iec103.ErrCallbackExited) || !errors.Is(err, iec103.ErrClosed) {
				t.Fatalf("Err = %v", err)
			}
			if c.name == "Authorizer" && o.count(OutcomeFailed) != 1 {
				t.Fatalf("outcomes %+v", o.all())
			}
		})
	}
	t.Run("OnState", func(t *testing.T) {
		x := site{name: "OnState"}
		s, pri := startSite(t, Config{OnState: func(st iec103.State, _ error) {
			if st == iec103.StateUp {
				exit()
			}
		}}, func(*Server) {}, x)
		select {
		case <-s.Done():
		case <-time.After(10 * time.Second):
			t.Fatal("the server did not stop")
		}
		if err := s.Err(); !errors.Is(err, iec103.ErrCallbackExited) || !errors.Is(err, iec103.ErrClosed) {
			t.Fatalf("Err = %v", err)
		}
		_ = s.Close()
		_ = pri.Close()
	})
}

// OnRequest is told every outcome with its sequence number; one that
// panics changes nothing.
func TestOnRequestFacts(t *testing.T) {
	var o outcomes
	s := newServer(t, Config{
		OnRequest: func(ev RequestEvent) {
			o.add(ev)
			panic("observer broke")
		},
	})
	drainStart(t, s)
	feed(t, s, []byte{0xFF}, false) // does not decode
	other := *gi
	other.CommonAddr = 9
	feed(t, s, enc(t, &other), false)
	feed(t, s, enc(t, gi), false)
	eventually(t, "three facts", func() bool { return len(o.all()) == 3 })
	evs := o.all()
	if evs[0].Outcome != OutcomeUndecodable || evs[0].Err == nil || evs[0].Seq != 0 {
		t.Errorf("undecodable: %+v", evs[0])
	}
	if evs[1].Outcome != OutcomeOtherCommonAddr || evs[1].CommonAddr != 9 || evs[1].Seq != 1 {
		t.Errorf("other address: %+v", evs[1])
	}
	if evs[2].Outcome != OutcomePassed || evs[2].Type != iec103.TypeGIInit || evs[2].Seq != 2 || evs[2].Fun != iec103.FunGlobal {
		t.Errorf("passed: %+v", evs[2])
	}
	// The general interrogation is answered without a Handler: an empty
	// cycle, its termination.
	eventually(t, "the answer", func() bool { return s.Pending(Class1) > 0 })
}

// The request the Authorizer is given is a copy: changing it changes
// nothing the server does.
func TestRequestIsACopy(t *testing.T) {
	got := make(chan *iec103.ASDU, 1)
	s := newServer(t, Config{
		Handler: HandlerFunc(func(_ *Server, a *iec103.ASDU) { got <- a }),
		Authorizer: func(_ context.Context, r Request) error {
			r.ASDU.Inf = 99
			r.ASDU.Body = iec103.GIInit{SCN: 77}
			return nil
		},
	})
	feed(t, s, enc(t, gi), false)
	a := <-got
	if a.Inf != iec103.InfGIEnd || a.Body.(iec103.GIInit).SCN != 1 {
		t.Fatalf("handled %v", a)
	}
}

// An ASDU fed without the octets it was decoded from is still decided,
// on the decoded ASDU itself.
func TestAuthorizerWithoutOctets(t *testing.T) {
	var asked atomic.Int32
	s := newServer(t, Config{Authorizer: func(_ context.Context, r Request) error {
		if r.ASDU != nil {
			asked.Add(1)
		}
		return &Refusal{}
	}})
	s.in <- inbound{a: gi, at: time.Now()}
	eventually(t, "the decision", func() bool { return asked.Load() == 1 })
}

// Without an Authorizer and OnRequest the decision allocates nothing
// (OBS-R02: cheap when unset).
func TestDecisionAllocationsUnset(t *testing.T) {
	s := newServer(t, Config{})
	m := &inbound{a: gi, raw: enc(t, gi)}
	if n := testing.AllocsPerRun(100, func() { s.decide(1, m) }); n != 0 {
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
	if (&Refusal{}).Error() == (&Refusal{Silent: true}).Error() {
		t.Error("refusal texts")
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
	s := newServer(t, Config{
		Handler: HandlerFunc(func(s *Server, a *iec103.ASDU) { _ = s.AckCommand(a, true) }),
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
	drainStart(t, s)
	for range 3 {
		feed(t, s, enc(t, gcmd), false)
	}
	var got []*iec103.ASDU
	eventually(t, "three answers", func() bool { got = append(got, class1All(t, s)...); return len(got) == 3 })
	want := []iec103.Cause{iec103.CauseCommandNack, iec103.CauseCommandNack, iec103.CauseCommandAck}
	for i, a := range got {
		if a.Cause != want[i] {
			t.Errorf("answer %d: %s, want cause %s", i, a, want[i])
		}
	}
}
