// SPDX-License-Identifier: MIT

package e2e

import (
	"context"
	"errors"
	"net"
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
// passes on what it receives.
func startHeld(t *testing.T, mode iec101.Mode) (*client.Client, *server.Server, *held, chan *asdu.ASDU) {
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
	c, err := client.New(a, client.Config{Params: p, LinkAddr: 3, OwnAddr: 1,
		PollInterval: 10 * time.Millisecond, RetryInterval: 50 * time.Millisecond, TestInterval: -1,
		Handler: func(a *asdu.ASDU) { got <- a }})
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
