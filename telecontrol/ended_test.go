// SPDX-License-Identifier: MIT

package telecontrol

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"
)

func TestConflicting(t *testing.T) {
	cmd := func(ca asdu.CommonAddr, ioa asdu.IOA) *asdu.ASDU {
		return asdu.New(asdu.CauseActivation, ca, asdu.SingleCommand{IOA: ioa})
	}
	for _, tc := range []struct {
		name string
		a, b *asdu.ASDU
		want bool
	}{
		{"same request", cmd(1, 5), cmd(1, 5), true},
		{"another value", cmd(1, 5), asdu.New(asdu.CauseActivation, 1, asdu.SingleCommand{IOA: 5, Value: true}), true},
		{"another station", cmd(1, 5), cmd(2, 5), false},
		{"another object", cmd(1, 5), cmd(1, 6), false},
		{"another type", cmd(1, 5), asdu.New(asdu.CauseActivation, 1, asdu.DoubleCommand{IOA: 5}), false},
		{"broadcast first", cmd(0xFF, 5), cmd(1, 5), true},
		{"broadcast second", cmd(1, 5), cmd(0xFF, 5), true},
		{"no object", &asdu.ASDU{Type: asdu.C_SC_NA_1, CommonAddr: 1}, cmd(1, 5), false},
	} {
		if got := Conflicting(p, tc.a, tc.b); got != tc.want {
			t.Errorf("%s: Conflicting = %v", tc.name, got)
		}
	}
}

// held is a Requester whose Send records the requests and answers none.
func held() (*Requester, chan *asdu.ASDU) {
	sent := make(chan *asdu.ASDU, 128)
	r := &Requester{Params: p, Timeout: time.Second, AbandonTimeout: time.Minute}
	r.Send = func(_ context.Context, req *asdu.ASDU) error { sent <- req; return nil }
	return r, sent
}

// expired returns a context that has ended.
func expired() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

func wantPending(t *testing.T, what string, err error) {
	t.Helper()
	if !errors.Is(err, ErrBusy) || !errors.Is(err, ErrPending) {
		t.Errorf("%s: %v, want ErrBusy and ErrPending", what, err)
	}
}

func waiting(r *Requester) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.abandoned
}

// A command that ended without its confirmation holds every request its
// confirmation could answer until the confirmation arrives: that one is
// handed to no request and reported as not consumed, for the application.
func TestEndedCommandWaitsForItsConfirmation(t *testing.T) {
	r, sent := held()
	on := asdu.SingleCommand{IOA: 5, Value: true}
	if err := r.Command(expired(), 1, on, false); !errors.Is(err, context.Canceled) {
		t.Fatalf("command: %v", err)
	}
	req := <-sent
	wantPending(t, "the same command", r.Command(context.Background(), 1, on, false))
	wantPending(t, "another value", r.Command(context.Background(), 1, asdu.SingleCommand{IOA: 5}, false))
	wantPending(t, "to the broadcast address", r.Command(context.Background(), 0xFF, on, false))
	if len(sent) != 0 {
		t.Fatal("a refused request was sent")
	}
	// A termination is not the answer that ends it.
	if r.Dispatch(req.Reply(asdu.CauseActivationTerm, false)) || waiting(r) != 1 {
		t.Error("termination before the confirmation")
	}
	if r.Dispatch(req.Reply(asdu.CauseActivationCon, false)) {
		t.Error("the late confirmation was consumed")
	}
	if r.StaleDropped() != 2 || r.StaleTimeouts() != 0 || waiting(r) != 0 {
		t.Errorf("StaleDropped %d, StaleTimeouts %d, %d waiting", r.StaleDropped(), r.StaleTimeouts(), waiting(r))
	}
	// Released: the next command is the station's to answer.
	done := make(chan error, 1)
	go func() { done <- r.Command(context.Background(), 1, asdu.SingleCommand{IOA: 5}, false) }()
	off := <-sent
	if !r.Dispatch(off.Reply(asdu.CauseActivationCon, true)) {
		t.Error("the refusal of the next command was not consumed")
	}
	var neg *NegativeError
	if err := <-done; !errors.As(err, &neg) {
		t.Errorf("next command: %v, want the station's refusal", err)
	}
}

// An interrogation that ended after its confirmation takes the rest of its
// answer from every other request: the data and the termination are
// counted and not consumed, and the termination releases it. An earlier
// termination does not, before the confirmation.
func TestEndedInterrogationTakesTheRestOfItsAnswer(t *testing.T) {
	r, sent := held()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := r.Interrogate(ctx, 1, asdu.QOIStation); done <- err }()
	req := <-sent
	r.Dispatch(req.Reply(asdu.CauseActivationTerm, false)) // an earlier one's
	r.Dispatch(req.Reply(asdu.CauseActivationCon, false))
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("interrogation: %v", err)
	}
	// A read of the same station is independent.
	go func() { _, err := r.Read(context.Background(), 1, 7); done <- err }()
	<-sent
	data := asdu.New(asdu.CauseInterrogatedStation, 1, asdu.SinglePoint{IOA: 7})
	if r.Dispatch(data) {
		t.Error("data consumed")
	}
	if r.Dispatch(asdu.New(asdu.CauseRequest, 1, asdu.SinglePoint{IOA: 7})); <-done != nil {
		t.Error("the read did not get its answer")
	}
	if r.Dispatch(req.Reply(asdu.CauseActivationTerm, false)) {
		t.Error("termination consumed")
	}
	if r.StaleDropped() != 2 || waiting(r) != 0 {
		t.Errorf("StaleDropped %d, %d waiting", r.StaleDropped(), waiting(r))
	}
	// An ended read is released by its data.
	if _, err := r.Read(expired(), 1, 8); !errors.Is(err, context.Canceled) {
		t.Fatalf("read: %v", err)
	}
	<-sent
	if r.Dispatch(asdu.New(asdu.CauseRequest, 1, asdu.SinglePoint{IOA: 8})) || waiting(r) != 0 || r.StaleDropped() != 3 {
		t.Errorf("read: StaleDropped %d, %d waiting", r.StaleDropped(), waiting(r))
	}
}

// FailAll (the link was lost) releases no request that ended without its
// answer, and holds the requests it fails: the station may answer them
// once the link is up again. Their answers, the abandon timeout (counted)
// and ReleaseAll release them.
func TestEndedRequestRelease(t *testing.T) {
	r, sent := held()
	if err := r.ClockSync(expired(), 1, time.Now()); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	<-sent
	lost := errors.New("link lost")
	r.FailAll(lost)
	if waiting(r) != 1 {
		t.Errorf("FailAll released an ended request: %d waiting", waiting(r))
	}
	// A request FailAll ended is held once it returns.
	done := make(chan error, 1)
	go func() { done <- r.ResetProcess(context.Background(), 1, asdu.ResetProcessGeneral) }()
	reset := <-sent
	r.FailAll(lost)
	if err := <-done; !errors.Is(err, lost) {
		t.Errorf("request at FailAll: %v", err)
	}
	if waiting(r) != 2 {
		t.Errorf("request FailAll ended: %d waiting, want 2", waiting(r))
	}
	wantPending(t, "the request FailAll ended, again", r.ResetProcess(context.Background(), 1, asdu.ResetProcessGeneral))
	// Its answer, after the link came up again, releases it and is taken
	// by no other request.
	if r.Dispatch(reset.Reply(asdu.CauseActivationCon, false)) || waiting(r) != 1 {
		t.Errorf("late answer of the request FailAll ended: %d waiting", waiting(r))
	}

	// ReleaseAll releases what is held; nothing is held after it.
	r.ReleaseAll(lost)
	if waiting(r) != 0 {
		t.Errorf("ReleaseAll: %d waiting", waiting(r))
	}
	if err := r.ClockSync(expired(), 1, time.Now()); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	<-sent
	r.mu.Lock()
	n := len(r.exchanges)
	r.mu.Unlock()
	if n != 0 {
		t.Errorf("%d exchanges kept after ReleaseAll", n)
	}

	r, sent = held()
	r.AbandonTimeout = 20 * time.Millisecond
	if err := r.ClockSync(expired(), 1, time.Now()); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	<-sent
	deadline := time.Now().Add(5 * time.Second)
	for r.StaleTimeouts() != 1 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if waiting(r) != 0 || r.StaleTimeouts() != 1 {
		t.Errorf("timeout: %d waiting, StaleTimeouts %d", waiting(r), r.StaleTimeouts())
	}
	// Released first, its timer does nothing.
	r.mu.Lock()
	gone := r.remove(&exchange{})
	r.mu.Unlock()
	if gone {
		t.Error("remove of an exchange that is not registered")
	}
}

// An answer that arrives after FailAll ended a request, before that
// request returned, is taken by no request either: the end of its answer
// releases it at once, the rest of it holds it.
func TestAnswerBeforeFailedRequestReturned(t *testing.T) {
	r, sent := held()
	events := make(chan Ended, 4)
	r.OnEnded = func(e Ended) { events <- e }
	gi := asdu.New(asdu.CauseActivation, 1, asdu.Interrogation{Qualifier: asdu.QOIStation})
	x, err := r.begin(context.Background(), gi, func(a *asdu.ASDU) bool { return a.Cause == asdu.CauseInterrogatedStation },
		func(a *asdu.ASDU) bool { return a.Cause == asdu.CauseActivationTerm })
	if err != nil {
		t.Fatal(err)
	}
	<-sent
	r.FailAll(errors.New("link lost"))
	if r.Dispatch(asdu.New(asdu.CauseInterrogatedStation, 1, asdu.SinglePoint{IOA: 7})) {
		t.Error("data consumed")
	}
	term := gi.Reply(asdu.CauseActivationTerm, false)
	if r.Dispatch(term) {
		t.Error("termination consumed")
	}
	if e := <-events; e.Late != term {
		t.Errorf("OnEnded = %+v, want the termination", e)
	}
	r.end(x)
	if r.StaleDropped() != 2 || waiting(r) != 0 || len(r.exchanges) != 0 {
		t.Errorf("StaleDropped %d, %d waiting, %d exchanges", r.StaleDropped(), waiting(r), len(r.exchanges))
	}
}

func TestAbandonTimeoutDefault(t *testing.T) {
	for _, tc := range []struct {
		abandon, timeout, want time.Duration
	}{
		{time.Second, time.Minute, time.Second},
		{0, time.Minute, time.Minute},
		{-1, 0, DefaultAbandonTimeout},
	} {
		r := &Requester{AbandonTimeout: tc.abandon, Timeout: tc.timeout}
		if got := r.abandonTimeout(); got != tc.want {
			t.Errorf("AbandonTimeout %v, Timeout %v: %v, want %v", tc.abandon, tc.timeout, got, tc.want)
		}
	}
}

// At most MaxAbandoned requests wait for their answers: then every new
// request is refused until one is released.
func TestEndedRequestsBound(t *testing.T) {
	r, sent := held()
	for i := range MaxAbandoned {
		if err := r.Command(expired(), 1, asdu.SingleCommand{IOA: asdu.IOA(i + 1)}, false); !errors.Is(err, context.Canceled) {
			t.Fatalf("command %d: %v", i, err)
		}
		<-sent
	}
	err := r.Command(context.Background(), 2, asdu.SingleCommand{IOA: 1000}, false)
	wantPending(t, "a request beyond the bound", err)
	if want := fmt.Sprintf("%d ended requests", MaxAbandoned); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("error %v does not say %q", err, want)
	}
	r.Dispatch(asdu.New(asdu.CauseActivationCon, 1, asdu.SingleCommand{IOA: 1}))
	go func() { _ = r.Command(context.Background(), 2, asdu.SingleCommand{IOA: 1000}, false) }()
	req := <-sent
	r.Dispatch(req.Reply(asdu.CauseActivationCon, false))
	r.FailAll(errors.New("link lost"))
}

// A Send that returns ctx's error may have handed the request to the
// transport: it waits for its answer. One that fails otherwise was not
// sent and is forgotten.
func TestSendErrors(t *testing.T) {
	r := &Requester{Params: p, AbandonTimeout: time.Minute}
	r.Send = func(ctx context.Context, _ *asdu.ASDU) error { <-ctx.Done(); return ctx.Err() }
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if err := r.Command(ctx, 1, asdu.SingleCommand{IOA: 1}, false); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if waiting(r) != 1 {
		t.Errorf("%d waiting after Send ended at the deadline, want 1", waiting(r))
	}
	// A transport that failed after it wrote the request: held.
	boom := errors.New("boom")
	r.Send = func(context.Context, *asdu.ASDU) error { return boom }
	if err := r.Command(context.Background(), 1, asdu.SingleCommand{IOA: 2}, false); !errors.Is(err, boom) {
		t.Fatal(err)
	}
	if waiting(r) != 2 {
		t.Errorf("%d waiting after a Send that may have delivered the request, want 2", waiting(r))
	}
	// One that did not send it: forgotten, and its message is the error's.
	r.Send = func(context.Context, *asdu.ASDU) error { return NotSent(boom) }
	err := r.Command(context.Background(), 1, asdu.SingleCommand{IOA: 3}, false)
	if !errors.Is(err, boom) || !errors.Is(err, ErrNotSent) || err.Error() != boom.Error() {
		t.Fatalf("%v, want boom marked ErrNotSent", err)
	}
	r.mu.Lock()
	n := len(r.exchanges)
	r.mu.Unlock()
	if n != 2 || waiting(r) != 2 {
		t.Errorf("%d exchanges, %d waiting after a Send that did not send, want 2 and 2", n, waiting(r))
	}
	if NotSent(nil) != nil {
		t.Error("NotSent(nil) is not nil")
	}
}

// A mirror carries what tells its command from another one for the same
// object: the command state and S/E bit of a single, double or regulating
// step command, the S/E bit of a set point, the bits of a bitstring. The
// qualifier of command, the value of a set point and the time tag are not
// compared.
func TestMirroredCommands(t *testing.T) {
	at := asdu.At(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	for _, tc := range []struct {
		name     string
		req, got asdu.InformationObject
		want     bool
	}{
		{"single: same", asdu.SingleCommand{IOA: 5, Value: true}, asdu.SingleCommand{IOA: 5, Value: true}, true},
		{"single: other state", asdu.SingleCommand{IOA: 5, Value: true}, asdu.SingleCommand{IOA: 5}, false},
		{"single: select for execute", asdu.SingleCommand{IOA: 5}, asdu.SingleCommand{IOA: 5, Select: true}, false},
		{"single: other qualifier", asdu.SingleCommand{IOA: 5, Qualifier: 10}, asdu.SingleCommand{IOA: 5, Qualifier: 2}, true},
		{"single: other time", asdu.SingleCommand{IOA: 5, Time: at}, asdu.SingleCommand{IOA: 5, Time: asdu.At(time.Unix(0, 0))}, true},
		{"double: same", asdu.DoubleCommand{IOA: 5, Value: asdu.DoubleOn}, asdu.DoubleCommand{IOA: 5, Value: asdu.DoubleOn}, true},
		{"double: other state", asdu.DoubleCommand{IOA: 5, Value: asdu.DoubleOn}, asdu.DoubleCommand{IOA: 5, Value: asdu.DoubleOff}, false},
		{"double: select for execute", asdu.DoubleCommand{IOA: 5, Value: asdu.DoubleOn},
			asdu.DoubleCommand{IOA: 5, Value: asdu.DoubleOn, Select: true}, false},
		{"step: same", asdu.StepCommand{IOA: 5, Value: asdu.StepLower, Qualifier: 1}, asdu.StepCommand{IOA: 5, Value: asdu.StepLower}, true},
		{"step: other state", asdu.StepCommand{IOA: 5, Value: asdu.StepLower}, asdu.StepCommand{IOA: 5, Value: asdu.StepHigher}, false},
		{"step: select for execute", asdu.StepCommand{IOA: 5, Select: true}, asdu.StepCommand{IOA: 5}, false},
		{"normalized: other value", asdu.SetpointNormalized{IOA: 5, Value: 1}, asdu.SetpointNormalized{IOA: 5, Value: 2}, true},
		{"normalized: select for execute", asdu.SetpointNormalized{IOA: 5}, asdu.SetpointNormalized{IOA: 5, Select: true}, false},
		{"scaled: other value", asdu.SetpointScaled{IOA: 5, Value: 1}, asdu.SetpointScaled{IOA: 5, Value: 2}, true},
		{"scaled: select for execute", asdu.SetpointScaled{IOA: 5}, asdu.SetpointScaled{IOA: 5, Select: true}, false},
		{"float: other value", asdu.SetpointFloat{IOA: 5, Value: 1}, asdu.SetpointFloat{IOA: 5, Value: 2}, true},
		{"float: select for execute", asdu.SetpointFloat{IOA: 5}, asdu.SetpointFloat{IOA: 5, Select: true}, false},
		{"bitstring: same", asdu.BitstringCommand{IOA: 5, Value: 0xA5}, asdu.BitstringCommand{IOA: 5, Value: 0xA5}, true},
		{"bitstring: other bits", asdu.BitstringCommand{IOA: 5, Value: 0xA5}, asdu.BitstringCommand{IOA: 5, Value: 0x5A}, false},
		{"clock synchronization: other time", asdu.ClockSync{Time: at}, asdu.ClockSync{}, true},
	} {
		req := asdu.New(asdu.CauseActivation, 1, tc.req)
		a := asdu.New(asdu.CauseActivationCon, 1, tc.got)
		if got := Mirrored(p, req, a); got != tc.want {
			t.Errorf("%s: Mirrored = %v", tc.name, got)
		}
	}
	// A mirror whose object has another type than the request's.
	a := asdu.New(asdu.CauseActivationCon, 1, asdu.SingleCommand{IOA: 5})
	for _, o := range []asdu.InformationObject{
		asdu.DoubleCommand{IOA: 5}, asdu.StepCommand{IOA: 5}, asdu.SetpointNormalized{IOA: 5},
		asdu.SetpointScaled{IOA: 5}, asdu.SetpointFloat{IOA: 5}, asdu.BitstringCommand{IOA: 5},
	} {
		req := asdu.New(asdu.CauseActivation, 1, o)
		a.Type = req.Type
		if Mirrored(p, req, a) {
			t.Errorf("%T taken for a mirror of %T", a.First(), o)
		}
	}
}

// A late confirmation that arrives after the abandon timeout released its
// command is not taken by a later command for the same object with the
// other command state or S/E bit: that command takes its own answer, the
// station's refusal.
func TestLateConfirmationAfterRelease(t *testing.T) {
	for _, tc := range []struct {
		name        string
		first, then asdu.SingleCommand
	}{
		{"on, then off", asdu.SingleCommand{IOA: 5, Value: true}, asdu.SingleCommand{IOA: 5}},
		{"select, then execute", asdu.SingleCommand{IOA: 6, Value: true, Select: true}, asdu.SingleCommand{IOA: 6, Value: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, sent := held()
			r.AbandonTimeout = 10 * time.Millisecond
			if err := r.Command(expired(), 1, tc.first, false); !errors.Is(err, context.Canceled) {
				t.Fatalf("first command: %v", err)
			}
			first := <-sent
			deadline := time.Now().Add(5 * time.Second)
			for r.StaleTimeouts() != 1 && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			if waiting(r) != 0 {
				t.Fatal("the first command was not released")
			}
			done := make(chan error, 1)
			go func() { done <- r.Command(context.Background(), 1, tc.then, false) }()
			then := <-sent
			if r.Dispatch(first.Reply(asdu.CauseActivationCon, false)) {
				t.Error("the late confirmation was consumed")
			}
			select {
			case err := <-done:
				t.Fatalf("the second command returned %v with the first one's confirmation", err)
			default:
			}
			if !r.Dispatch(then.Reply(asdu.CauseActivationCon, true)) {
				t.Error("the refusal of the second command was not consumed")
			}
			var neg *NegativeError
			if err := <-done; !errors.As(err, &neg) {
				t.Errorf("second command: %v, want the station's refusal", err)
			}
		})
	}
}

// OnEnded is told of every request that ended without its answer, once,
// when it is released: by its late answer, by the abandon timeout or by
// ReleaseAll; not by FailAll. It is not told of a request answered in
// time.
func TestOnEnded(t *testing.T) {
	r, sent := held()
	events := make(chan Ended, 8)
	r.OnEnded = func(e Ended) { events <- e }
	next := func() Ended {
		t.Helper()
		select {
		case e := <-events:
			return e
		case <-time.After(5 * time.Second):
			t.Fatal("OnEnded was not called")
			return Ended{}
		}
	}

	// Late.
	if err := r.Command(expired(), 1, asdu.SingleCommand{IOA: 1}, false); err == nil {
		t.Fatal("command with an ended context succeeded")
	}
	req := <-sent
	con := req.Reply(asdu.CauseActivationCon, false)
	r.Dispatch(con)
	if e := next(); e.Request != req || e.Late != con || e.Err != nil {
		t.Errorf("late: %+v", e)
	}
	// Released by FailAll.
	if _, err := r.Interrogate(expired(), 1, asdu.QOIStation); err == nil {
		t.Fatal("interrogation with an ended context succeeded")
	}
	gi := <-sent
	r.FailAll(errors.New("link lost"))
	// Released by the abandon timeout.
	r.AbandonTimeout = 10 * time.Millisecond
	if _, err := r.Read(expired(), 1, 9); err == nil {
		t.Fatal("read with an ended context succeeded")
	}
	rd := <-sent
	if e := next(); e.Request != rd || e.Late != nil || !errors.Is(e.Err, ErrAnswerOverdue) {
		t.Errorf("abandon timeout: %+v", e)
	}
	// Answered in time.
	done := make(chan error, 1)
	go func() { done <- r.Command(context.Background(), 1, asdu.SingleCommand{IOA: 2}, false) }()
	req = <-sent
	r.Dispatch(req.Reply(asdu.CauseActivationCon, false))
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	select {
	case e := <-events:
		t.Errorf("OnEnded told of %+v", e)
	default:
	}
	// Released by ReleaseAll.
	closed := errors.New("closed")
	r.ReleaseAll(closed)
	if e := next(); e.Request != gi || e.Late != nil || !errors.Is(e.Err, closed) {
		t.Errorf("ReleaseAll: %+v", e)
	}
}
