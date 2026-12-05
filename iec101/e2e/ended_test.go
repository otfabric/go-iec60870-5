// SPDX-License-Identifier: MIT

package e2e

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"
	"github.com/otfabric/go-iec60870-5/iec101"
	"github.com/otfabric/go-iec60870-5/iec101/client"
	"github.com/otfabric/go-iec60870-5/iec101/server"
	"github.com/otfabric/go-iec60870-5/telecontrol"
)

// held is a station that does not answer by itself: it hands every
// request to the test, which answers when it chooses.
type held struct{ reqs chan *asdu.ASDU }

func (st *held) HandleASDU(_ *server.Server, a *asdu.ASDU) { st.reqs <- a }

// startHeld connects a client to a held station; the client's Handler
// passes on what it receives. mods change the client's configuration.
func startHeld(t *testing.T, mode iec101.Mode, mods ...func(*client.Config)) (*client.Client, *server.Server, *held, chan *asdu.ASDU) {
	t.Helper()
	return startHeldOn(t, mode, func(rw io.ReadWriteCloser) io.ReadWriteCloser { return rw }, mods...)
}

// startHeldOn is startHeld with the client's end of the line wrapped.
func startHeldOn(t *testing.T, mode iec101.Mode, wrap func(io.ReadWriteCloser) io.ReadWriteCloser,
	mods ...func(*client.Config)) (*client.Client, *server.Server, *held, chan *asdu.ASDU) {
	t.Helper()
	a, b := net.Pipe()
	p := params(mode)
	st := &held{reqs: make(chan *asdu.ASDU, 16)}
	s, err := server.New(b, server.Config{Params: p, LinkAddr: 3, Remote: 1, CommonAddr: ca, Handler: st,
		RetryInterval: 50 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan *asdu.ASDU, 64)
	cfg := client.Config{Params: p, LinkAddr: 3, OwnAddr: 1,
		PollInterval: 10 * time.Millisecond, RetryInterval: 50 * time.Millisecond, TestInterval: -1,
		Handler: func(a *asdu.ASDU) { got <- a }}
	for _, mod := range mods {
		mod(&cfg)
	}
	c, err := client.New(wrap(a), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close(); _ = s.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.WaitUp(ctx); err != nil {
		t.Fatal(err)
	}
	return c, s, st, got
}

func heldRequest(t *testing.T, st *held) *asdu.ASDU {
	t.Helper()
	select {
	case a := <-st.reqs:
		return a
	case <-time.After(5 * time.Second):
		t.Fatal("no request reached the station")
		return nil
	}
}

// awaitHandler waits until the Handler receives an ASDU of type typ with
// cause cause.
func awaitHandler(t *testing.T, got chan *asdu.ASDU, typ asdu.TypeID, cause asdu.Cause) *asdu.ASDU {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case a := <-got:
			if a.Type == typ && a.Cause == cause {
				return a
			}
		case <-timeout:
			t.Fatalf("the Handler did not receive %s %s", typ, cause)
			return nil
		}
	}
}

func floats(data []*asdu.ASDU) []float32 {
	var out []float32
	for _, a := range data {
		for _, o := range a.Objects {
			if v, ok := o.(asdu.MeasuredFloat); ok {
				out = append(out, v.Value)
			}
		}
	}
	return out
}

func pending(err error) bool {
	return errors.Is(err, telecontrol.ErrBusy) && errors.Is(err, telecontrol.ErrPending)
}

// An interrogation that ended at its deadline waits for its answer: an
// identical interrogation is refused until the station has answered the
// first, whose answer reaches the Handler and is taken by no request; the
// next interrogation returns its own answer only.
func TestLateAnswerNotTakenByNextRequest(t *testing.T) {
	for _, mode := range []iec101.Mode{iec101.ModeUnbalanced, iec101.ModeBalanced} {
		t.Run(mode.String(), func(t *testing.T) {
			c, s, st, got := startHeld(t, mode)
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			_, err := c.Interrogate(ctx, ca, asdu.QOIStation)
			cancel()
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("first interrogation: %v", err)
			}
			first := heldRequest(t, st)

			type result struct {
				data []*asdu.ASDU
				err  error
			}
			done := make(chan result, 1)
			go func() {
				data, err := c.Interrogate(context.Background(), ca, asdu.QOIStation)
				done <- result{data, err}
			}()
			select {
			case r := <-done:
				if !pending(r.err) {
					t.Fatalf("interrogation while the first awaits its answer: %v, want ErrBusy and ErrPending", r.err)
				}
			case second := <-st.reqs:
				// The second interrogation went out: the station's answers
				// to both, in order, can no longer be told apart.
				_ = s.Confirm(first)
				_ = s.Send(asdu.New(asdu.CauseInterrogatedStation, ca, asdu.MeasuredFloat{IOA: 200, Value: 111}))
				_ = s.Terminate(first)
				_ = s.Confirm(second)
				_ = s.Send(asdu.New(asdu.CauseInterrogatedStation, ca, asdu.MeasuredFloat{IOA: 200, Value: 222}))
				_ = s.Terminate(second)
				r := <-done
				t.Fatalf("an identical interrogation was sent while the first awaited its answer; it returned %v, %v",
					floats(r.data), r.err)
			}

			// The answer to the first reaches the Handler and releases it.
			_ = s.Confirm(first)
			_ = s.Send(asdu.New(asdu.CauseInterrogatedStation, ca, asdu.MeasuredFloat{IOA: 200, Value: 111}))
			_ = s.Terminate(first)
			awaitHandler(t, got, asdu.C_IC_NA_1, asdu.CauseActivationCon)
			awaitHandler(t, got, asdu.C_IC_NA_1, asdu.CauseActivationTerm)
			if n := c.StaleDropped(); n != 3 {
				t.Errorf("StaleDropped = %d, want 3 (confirmation, data, termination)", n)
			}

			go func() {
				data, err := c.Interrogate(context.Background(), ca, asdu.QOIStation)
				done <- result{data, err}
			}()
			second := heldRequest(t, st)
			_ = s.Confirm(second)
			_ = s.Send(asdu.New(asdu.CauseInterrogatedStation, ca, asdu.MeasuredFloat{IOA: 200, Value: 222}))
			_ = s.Terminate(second)
			r := <-done
			if v := floats(r.data); r.err != nil || len(v) != 1 || v[0] != 222 {
				t.Errorf("second interrogation returned %v, %v; want [222]", v, r.err)
			}
			if n := c.StaleTimeouts(); n != 0 {
				t.Errorf("StaleTimeouts = %d, want 0", n)
			}
		})
	}
}

// A command that ended at its deadline waits for its confirmation: a
// command to the same object with another value is refused until the
// confirmation has arrived, which reaches the Handler and completes no
// other command. The station's refusal of the next command is that
// command's answer.
func TestConfirmationAcceptedOnlyForItsCommand(t *testing.T) {
	for _, mode := range []iec101.Mode{iec101.ModeUnbalanced, iec101.ModeBalanced} {
		t.Run(mode.String(), func(t *testing.T) {
			c, s, st, got := startHeld(t, mode)
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			err := c.Command(ctx, ca, asdu.SingleCommand{IOA: 500, Value: true})
			cancel()
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("command on: %v", err)
			}
			on := heldRequest(t, st)

			done := make(chan error, 1)
			go func() { done <- c.Command(context.Background(), ca, asdu.SingleCommand{IOA: 500, Value: false}) }()
			select {
			case err := <-done:
				if !pending(err) {
					t.Fatalf("command off while on awaits its confirmation: %v, want ErrBusy and ErrPending", err)
				}
			case off := <-st.reqs:
				// The station confirms on, late, and refuses off.
				_ = s.Confirm(on)
				_ = s.Negative(off)
				t.Fatalf("command off was sent while on awaited its confirmation; it returned %v", <-done)
			}

			_ = s.Confirm(on)
			a := awaitHandler(t, got, asdu.C_SC_NA_1, asdu.CauseActivationCon)
			if o, ok := a.First().(asdu.SingleCommand); !ok || !o.Value {
				t.Errorf("Handler received %v, want the confirmation of on", a.Objects)
			}
			if n := c.StaleDropped(); n != 1 {
				t.Errorf("StaleDropped = %d, want 1", n)
			}

			go func() { done <- c.Command(context.Background(), ca, asdu.SingleCommand{IOA: 500, Value: false}) }()
			off := heldRequest(t, st)
			_ = s.Negative(off)
			var neg *telecontrol.NegativeError
			if err := <-done; !errors.As(err, &neg) {
				t.Errorf("command off refused by the station: %v, want a NegativeError", err)
			}
		})
	}
}

// endedEvent waits for the next event of OnEnded.
func endedEvent(t *testing.T, events chan telecontrol.Ended) telecontrol.Ended {
	t.Helper()
	select {
	case e := <-events:
		return e
	case <-time.After(5 * time.Second):
		t.Fatal("OnEnded was not called")
		return telecontrol.Ended{}
	}
}

// A command released by its abandon timeout is reported with its outcome
// unknown. Its confirmation, arriving later still, is not taken for a
// command with the other command state or S/E bit: the station's refusal
// of that one is its answer. A command whose confirmation arrives within
// the abandon timeout is reported late, with that confirmation; Close
// reports what is still waiting, before StateClosed.
func TestEndedCommandsReported(t *testing.T) {
	for _, mode := range []iec101.Mode{iec101.ModeUnbalanced, iec101.ModeBalanced} {
		t.Run(mode.String(), func(t *testing.T) {
			events := make(chan telecontrol.Ended, 16)
			var mu sync.Mutex
			var order []string // the calls of OnEnded and OnState(StateClosed)
			c, s, st, got := startHeld(t, mode, func(cfg *client.Config) {
				cfg.AbandonTimeout = 100 * time.Millisecond
				cfg.OnEnded = func(e telecontrol.Ended) {
					mu.Lock()
					order = append(order, e.Request.Type.String())
					mu.Unlock()
					events <- e
				}
				cfg.OnState = func(st iec101.State, _ error) {
					if st == iec101.StateClosed {
						mu.Lock()
						order = append(order, st.String())
						mu.Unlock()
					}
				}
			})
			short := func(obj asdu.InformationObject) error {
				ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
				defer cancel()
				return c.Command(ctx, ca, obj)
			}
			for _, tc := range []struct {
				name      string
				sent, now asdu.InformationObject
			}{
				{"on, then off", asdu.SingleCommand{IOA: 501, Value: true}, asdu.SingleCommand{IOA: 501}},
				{"select, then execute", asdu.SingleCommand{IOA: 502, Select: true}, asdu.SingleCommand{IOA: 502}},
			} {
				if err := short(tc.sent); !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("%s: first command: %v", tc.name, err)
				}
				first := heldRequest(t, st)
				e := endedEvent(t, events)
				if e.Request == nil || e.Request.Type != asdu.C_SC_NA_1 || e.Request.First().Address() != tc.sent.Address() ||
					e.Late != nil || !errors.Is(e.Err, telecontrol.ErrAnswerOverdue) {
					t.Errorf("%s: OnEnded %+v, want the first command with its outcome unknown", tc.name, e)
				}
				done := make(chan error, 1)
				go func() { done <- c.Command(context.Background(), ca, tc.now) }()
				second := heldRequest(t, st)
				_ = s.Confirm(first)
				a := awaitHandler(t, got, asdu.C_SC_NA_1, asdu.CauseActivationCon)
				if o, ok := a.First().(asdu.SingleCommand); !ok || o != tc.sent {
					t.Errorf("%s: Handler received %v, want the late confirmation", tc.name, a.Objects)
				}
				_ = s.Negative(second)
				var neg *telecontrol.NegativeError
				if err := <-done; !errors.As(err, &neg) {
					t.Errorf("%s: second command: %v, want the station's refusal", tc.name, err)
				}
			}

			// Late within the abandon timeout.
			if err := short(asdu.DoubleCommand{IOA: 503, Value: asdu.DoubleOn}); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("double command: %v", err)
			}
			dc := heldRequest(t, st)
			_ = s.Confirm(dc)
			if e := endedEvent(t, events); e.Request == nil || e.Request.Type != asdu.C_DC_NA_1 || e.Late == nil ||
				e.Late.Cause != asdu.CauseActivationCon || e.Err != nil {
				t.Errorf("OnEnded %+v, want the double command with its late confirmation", e)
			}

			// Close releases what waits: a step command the station took,
			// whose caller gave up before its answer.
			sctx, scancel := context.WithCancel(context.Background())
			stepDone := make(chan error, 1)
			go func() { stepDone <- c.Command(sctx, ca, asdu.StepCommand{IOA: 504, Value: asdu.StepHigher}) }()
			heldRequest(t, st)
			scancel()
			if err := <-stepDone; !errors.Is(err, context.Canceled) || errors.Is(err, telecontrol.ErrNotSent) {
				t.Fatalf("step command: %v, want its context's error, sent", err)
			}
			_ = c.Close()
			if e := endedEvent(t, events); e.Request == nil || e.Request.Type != asdu.C_RC_NA_1 || e.Late != nil ||
				!errors.Is(e.Err, iec101.ErrClosed) {
				t.Errorf("OnEnded %+v, want the step command released by Close", e)
			}
			mu.Lock()
			if n := len(order); n < 2 || order[n-2] != asdu.C_RC_NA_1.String() || order[n-1] != iec101.StateClosed.String() {
				t.Errorf("calls %v, want OnEnded for the step command, then OnState(StateClosed)", order)
			}
			mu.Unlock()
			if n := c.StaleTimeouts(); n != 2 {
				t.Errorf("StaleTimeouts = %d, want 2", n)
			}
		})
	}
}

// expired returns a context that has ended.
func expired() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

// The station may still confirm a command once the link went down and was
// initialized again. A set point that ended before its confirmation stays
// held across that: its late confirmation completes no later set point to
// the same object, which a station that refuses it answers with its
// refusal.
func TestEndedHeldAcrossLinkReinit(t *testing.T) {
	for _, mode := range []iec101.Mode{iec101.ModeUnbalanced, iec101.ModeBalanced} {
		t.Run(mode.String(), func(t *testing.T) {
			var line *flaky
			// The abandon timeout is far above the test's length: 18 is held
			// across the link loss by that rule alone, not released by its
			// timeout however long the link takes to go down and come up.
			c, s, st, got := startHeldOn(t, mode, func(rw io.ReadWriteCloser) io.ReadWriteCloser {
				line = &flaky{ReadWriteCloser: rw}
				return line
			}, func(cfg *client.Config) { cfg.AbandonTimeout = time.Minute })
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			err := c.Command(ctx, ca, asdu.SetpointScaled{IOA: 600, Value: 18})
			cancel()
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("set point 18: %v", err)
			}
			first := heldRequest(t, st)

			line.off.Store(true)
			tctx, tcancel := context.WithTimeout(context.Background(), time.Second)
			_ = c.TestCommand(tctx, ca) // into the cut line: the link goes down
			tcancel()
			deadline := time.Now().Add(5 * time.Second)
			for c.State() == iec101.StateUp {
				if time.Now().After(deadline) {
					t.Fatal("link loss not detected")
				}
				time.Sleep(time.Millisecond)
			}
			line.off.Store(false)
			wctx, wcancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer wcancel()
			if err := c.WaitUp(wctx); err != nil {
				t.Fatal(err)
			}

			done := make(chan error, 1)
			go func() { done <- c.Command(context.Background(), ca, asdu.SetpointScaled{IOA: 600, Value: 28}) }()
			select {
			case err := <-done:
				if !pending(err) {
					t.Fatalf("set point 28 after the link came up again: %v, want ErrBusy and ErrPending", err)
				}
			case second := <-st.reqs:
				_ = s.Confirm(first)
				_ = s.Negative(second)
				t.Fatalf("set point 28 was sent while 18 awaited its confirmation; it returned %v, and the station refused it", <-done)
			}
			_ = s.Confirm(first)
			awaitHandler(t, got, asdu.C_SE_NB_1, asdu.CauseActivationCon)

			go func() { done <- c.Command(context.Background(), ca, asdu.SetpointScaled{IOA: 600, Value: 28}) }()
			_ = s.Negative(heldRequest(t, st))
			var neg *telecontrol.NegativeError
			if err := <-done; !errors.As(err, &neg) {
				t.Errorf("set point 28: %v, want the station's refusal", err)
			}
		})
	}
}
