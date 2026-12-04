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

// FailAll releases the requests that ended without their answer; so does
// the abandon timeout, which counts them.
func TestEndedRequestRelease(t *testing.T) {
	r, sent := held()
	if err := r.ClockSync(expired(), 1, time.Now()); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	<-sent
	lost := errors.New("link lost")
	r.FailAll(lost)
	if waiting(r) != 0 || r.StaleTimeouts() != 0 {
		t.Errorf("FailAll: %d waiting, StaleTimeouts %d", waiting(r), r.StaleTimeouts())
	}
	// The exchange FailAll ended is not kept after its request returns.
	done := make(chan error, 1)
	go func() { done <- r.ResetProcess(context.Background(), 1, asdu.ResetProcessGeneral) }()
	<-sent
	r.FailAll(lost)
	if err := <-done; !errors.Is(err, lost) {
		t.Errorf("request at FailAll: %v", err)
	}
	r.mu.Lock()
	n := len(r.exchanges)
	r.mu.Unlock()
	if n != 0 {
		t.Errorf("%d exchanges kept after FailAll", n)
	}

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
	// Released by FailAll first, its timer does nothing.
	r.mu.Lock()
	gone := r.remove(&exchange{})
	r.mu.Unlock()
	if gone {
		t.Error("remove of an exchange that is not registered")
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
	boom := errors.New("boom")
	r.Send = func(context.Context, *asdu.ASDU) error { return boom }
	if err := r.Command(context.Background(), 1, asdu.SingleCommand{IOA: 2}, false); !errors.Is(err, boom) {
		t.Fatal(err)
	}
	r.mu.Lock()
	n := len(r.exchanges)
	r.mu.Unlock()
	if n != 1 || waiting(r) != 1 {
		t.Errorf("%d exchanges, %d waiting after a failed Send", n, waiting(r))
	}
}
