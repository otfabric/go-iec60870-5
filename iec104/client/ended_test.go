// SPDX-License-Identifier: MIT

package client

import (
	"bytes"
	"context"
	"errors"
	"log"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	iec60870 "github.com/otfabric/go-iec60870-5"
	"github.com/otfabric/go-iec60870-5/asdu"
	iec104 "github.com/otfabric/go-iec60870-5/iec104"
	"github.com/otfabric/go-iec60870-5/iec104/internal/testutil"
	"github.com/otfabric/go-iec60870-5/iec104/server"
	"github.com/otfabric/go-iec60870-5/internal/lane"
	"github.com/otfabric/go-iec60870-5/telecontrol"
)

// heldReq is a request that reached a held station, with its session.
type heldReq struct {
	s   *server.Session
	req *asdu.ASDU
}

// heldStation is a station that does not answer by itself: it hands every
// request to the test, which answers when it chooses.
func heldStation(t *testing.T) (string, chan heldReq) {
	t.Helper()
	ch := make(chan heldReq, 16)
	srv, err := server.New(server.HandlerFunc(func(s *server.Session, a *asdu.ASDU) { ch <- heldReq{s, a} }),
		server.WithParams(testutil.Params()))
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return ln.Addr().String(), ch
}

func takeHeld(t *testing.T, ch chan heldReq) heldReq {
	t.Helper()
	select {
	case h := <-ch:
		return h
	case <-time.After(5 * time.Second):
		t.Fatal("no request reached the station")
		return heldReq{}
	}
}

func dialHeld(t *testing.T, addr string, opts ...Option) *Client {
	t.Helper()
	opts = append([]Option{WithParams(testutil.Params())}, opts...)
	c, err := Dial(context.Background(), addr, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// answer sends what the station answers an interrogation with: the
// confirmation, one value and the termination.
func answer(h heldReq, v int16) {
	_ = h.s.Confirm(h.req)
	interrogated(h, v)
	_ = h.s.Terminate(h.req)
}

func interrogated(h heldReq, v int16) {
	_ = h.s.Send(h.s.Context(), asdu.New(asdu.CauseInterrogatedStation, h.req.CommonAddr, asdu.MeasuredScaled{IOA: 9, Value: v}))
}

func scaledValues(data []*asdu.ASDU) []int16 {
	var out []int16
	for _, a := range data {
		for _, o := range a.Objects {
			if v, ok := o.(asdu.MeasuredScaled); ok {
				out = append(out, v.Value)
			}
		}
	}
	return out
}

type giResult struct {
	data []*asdu.ASDU
	err  error
}

// WithRetry repeats an interrogation whose attempt ended at the request
// timeout only once the answer of that attempt has arrived: the answer is
// taken by no attempt, and the interrogation returns the answer of the
// attempt that succeeded.
func TestRetryWaitsForEarlierAttempt(t *testing.T) {
	addr, ch := heldStation(t)
	waiting := make(chan struct{}, 1)
	c := dialHeld(t, addr, WithRequestTimeout(200*time.Millisecond), WithAbandonTimeout(time.Minute),
		WithRetry(Retry{Attempts: 2, Backoff: 10 * time.Millisecond}),
		withFailpoint(func(name string) {
			if name == "retry-waits" {
				select {
				case waiting <- struct{}{}:
				default:
				}
			}
		}))
	done := make(chan giResult, 1)
	go func() {
		data, err := c.Interrogate(context.Background(), 1, asdu.QOIStation)
		done <- giResult{data, err}
	}()
	first := takeHeld(t, ch)
	select {
	case <-waiting:
	case second := <-ch:
		// The second attempt went out while the first awaited its answer.
		answer(first, 111)
		answer(second, 222)
		r := <-done
		t.Fatalf("the second attempt was sent while the first awaited its answer; the interrogation returned %v, %v",
			scaledValues(r.data), r.err)
	}
	answer(first, 111)
	second := takeHeld(t, ch)
	answer(second, 222)
	r := <-done
	if v := scaledValues(r.data); r.err != nil || len(v) != 1 || v[0] != 222 {
		t.Errorf("Interrogate returned %v, %v; want [222]", v, r.err)
	}
	if n := c.StaleDropped(); n != 3 {
		t.Errorf("StaleDropped = %d, want 3 (the first attempt's confirmation, data and termination)", n)
	}
}

// The rest of the answer to an interrogation that ended at its deadline,
// after the confirmation and part of the data, is not mixed into the
// answer of the next interrogation: that one is refused until the rest
// has arrived, which reaches the Handler only.
func TestRestOfEndedInterrogationStaysOut(t *testing.T) {
	addr, ch := heldStation(t)
	got := make(chan *asdu.ASDU, 64)
	c := dialHeld(t, addr, WithAbandonTimeout(time.Minute), WithHandler(HandlerFunc(func(a *asdu.ASDU) { got <- a })))
	go func() {
		h := takeHeld(t, ch)
		_ = h.s.Confirm(h.req)
		interrogated(h, 110)
		ch <- h
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	data, err := c.Interrogate(ctx, 1, asdu.QOIStation)
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) || len(scaledValues(data)) != 1 {
		t.Fatalf("first interrogation: %v, %v", scaledValues(data), err)
	}
	first := takeHeld(t, ch)

	done := make(chan giResult, 1)
	go func() {
		data, err := c.Interrogate(context.Background(), 1, asdu.QOIStation)
		done <- giResult{data, err}
	}()
	select {
	case r := <-done:
		if !errors.Is(r.err, iec104.ErrBusy) || !errors.Is(r.err, iec104.ErrPending) {
			t.Fatalf("interrogation while the first awaits the rest of its answer: %v, want ErrBusy and ErrPending", r.err)
		}
	case second := <-ch:
		interrogated(first, 111)
		_ = first.s.Terminate(first.req)
		answer(second, 222)
		r := <-done
		t.Fatalf("an identical interrogation was sent while the first awaited its answer; it returned %v, %v",
			scaledValues(r.data), r.err)
	}
	interrogated(first, 111)
	_ = first.s.Terminate(first.req)
	// The Handler is given an ASDU after the requests have seen it.
	for a := (*asdu.ASDU)(nil); a == nil || a.Type != asdu.C_IC_NA_1 || a.Cause != asdu.CauseActivationTerm; {
		select {
		case a = <-got:
		case <-time.After(5 * time.Second):
			t.Fatal("the termination of the first interrogation did not reach the Handler")
		}
	}
	if n := c.StaleDropped(); n != 2 {
		t.Errorf("StaleDropped = %d, want 2 (the rest of the data and the termination)", n)
	}
	go func() {
		data, err := c.Interrogate(context.Background(), 1, asdu.QOIStation)
		done <- giResult{data, err}
	}()
	answer(takeHeld(t, ch), 222)
	r := <-done
	if v := scaledValues(r.data); r.err != nil || len(v) != 1 || v[0] != 222 {
		t.Errorf("second interrogation returned %v, %v; want [222]", v, r.err)
	}
}

func waitingExchanges(c *Client) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.abandoned
}

func wantPending(t *testing.T, what string, err error) {
	t.Helper()
	if !errors.Is(err, iec104.ErrBusy) || !errors.Is(err, iec104.ErrPending) {
		t.Errorf("%s: %v, want ErrBusy and ErrPending", what, err)
	}
}

// abandonCommand sends a command that the held station receives and does
// not answer before the command's context ends.
func abandonCommand(t *testing.T, c *Client, ch chan heldReq, ca asdu.CommonAddr, ioa asdu.IOA) heldReq {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := c.Command(ctx, ca, asdu.SingleCommand{IOA: ioa}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("command to %d: %v", ioa, err)
	}
	return takeHeld(t, ch)
}

func TestAbandonTimeoutOption(t *testing.T) {
	for _, tc := range []struct {
		opts []Option
		want time.Duration
	}{
		{[]Option{WithAbandonTimeout(time.Second)}, time.Second},
		{[]Option{WithAbandonTimeout(-1)}, 10 * time.Second},
		{[]Option{WithRequestTimeout(0)}, telecontrol.DefaultAbandonTimeout},
	} {
		c, err := New("127.0.0.1:1", tc.opts...)
		if err != nil {
			t.Fatal(err)
		}
		if got := c.abandonTimeout(); got != tc.want {
			t.Errorf("abandon timeout %v, want %v", got, tc.want)
		}
	}
}

// A command that ended without its confirmation holds the requests its
// confirmation could answer, also to the broadcast address, until the
// confirmation arrives: it is counted and completes no request.
func TestEndedCommandWaitsForItsConfirmation(t *testing.T) {
	addr, ch := heldStation(t)
	c := dialHeld(t, addr, WithAbandonTimeout(time.Minute))
	on := abandonCommand(t, c, ch, 1, 5)
	wantPending(t, "the same command", c.Command(context.Background(), 1, asdu.SingleCommand{IOA: 5}))
	wantPending(t, "to the broadcast address", c.Command(context.Background(), asdu.Broadcast, asdu.SingleCommand{IOA: 5}))
	_ = on.s.Confirm(on.req)
	testutil.Eventually(t, "the confirmation", func() bool { return waitingExchanges(c) == 0 })
	if c.StaleDropped() != 1 || c.StaleTimeouts() != 0 {
		t.Errorf("StaleDropped %d, StaleTimeouts %d", c.StaleDropped(), c.StaleTimeouts())
	}
	done := make(chan error, 1)
	go func() { done <- c.Command(context.Background(), 1, asdu.SingleCommand{IOA: 5}) }()
	h := takeHeld(t, ch)
	_ = h.s.Negative(h.req)
	var neg *iec104.NegativeError
	if err := <-done; !errors.As(err, &neg) {
		t.Errorf("next command: %v, want the station's refusal", err)
	}
}

// The end of the started period does not release a request that ended
// without its answer: the station sends a confirmation it owes once data
// transfer is started again, and no later request may take it. The loss
// of the connection releases it.
func TestEndedRequestsHeldAcrossStartedPeriods(t *testing.T) {
	addr, ch := heldStation(t)
	c := dialHeld(t, addr, WithAbandonTimeout(time.Minute))
	on := abandonCommand(t, c, ch, 1, 5)
	if err := c.StopDT(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := c.StartDT(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := waitingExchanges(c); n != 1 {
		t.Fatalf("%d requests wait for their answers after STOPDT and STARTDT, want 1", n)
	}
	wantPending(t, "the same command in the next started period", c.Command(context.Background(), 1, asdu.SingleCommand{IOA: 5}))
	_ = on.s.Confirm(on.req)
	testutil.Eventually(t, "the confirmation", func() bool { return waitingExchanges(c) == 0 })
	h := abandonCommand(t, c, ch, 1, 6)
	_ = h.s.Close()
	testutil.Eventually(t, "released with the connection", func() bool { return waitingExchanges(c) == 0 })
	if c.StaleTimeouts() != 0 || c.StaleDropped() != 1 {
		t.Errorf("StaleTimeouts %d, StaleDropped %d", c.StaleTimeouts(), c.StaleDropped())
	}
}

// A request still waiting for its answer when the started period ends
// returns ErrNotStarted at once and is held as one that ended at its
// deadline: its answer in the next period is taken by no later request.
func TestWaitingRequestHeldAtStopDT(t *testing.T) {
	addr, ch := heldStation(t)
	r := &recorder{}
	c := dialHeld(t, addr, append(r.options(), WithAbandonTimeout(time.Minute))...)
	done := make(chan error, 1)
	go func() { done <- c.Command(context.Background(), 1, asdu.SetpointScaled{IOA: 7, Value: 18}) }()
	h := takeHeld(t, ch)
	if err := c.StopDT(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, iec104.ErrNotStarted) {
		t.Fatalf("command waiting at STOPDT: %v, want ErrNotStarted", err)
	}
	if err := c.StartDT(context.Background()); err != nil {
		t.Fatal(err)
	}
	wantPending(t, "another set point", c.Command(context.Background(), 1, asdu.SetpointScaled{IOA: 7, Value: 28}))
	_ = h.s.Confirm(h.req)
	if e := r.endedEvents(t, 1)[0]; e.Late == nil || e.Request.First().(asdu.SetpointScaled).Value != 18 {
		t.Errorf("ended event: %+v, want the late confirmation of 18", e)
	}
	go func() { done <- c.Command(context.Background(), 1, asdu.SetpointScaled{IOA: 7, Value: 28}) }()
	h = takeHeld(t, ch)
	if v := h.req.First().(asdu.SetpointScaled).Value; v != 28 {
		t.Fatalf("station received %d", v)
	}
	_ = h.s.Confirm(h.req)
	if err := <-done; err != nil {
		t.Errorf("second set point: %v", err)
	}
}

// At most telecontrol.MaxAbandoned requests wait for their answers: then
// every new request is refused.
func TestEndedRequestsBound(t *testing.T) {
	addr, ch := heldStation(t)
	c := dialHeld(t, addr, WithAbandonTimeout(time.Minute), WithRequestTimeout(200*time.Millisecond))
	errs := make(chan error, telecontrol.MaxAbandoned)
	for i := range telecontrol.MaxAbandoned {
		go func() { errs <- c.Command(context.Background(), 1, asdu.SingleCommand{IOA: asdu.IOA(i + 1)}) }()
	}
	for range telecontrol.MaxAbandoned {
		if err := <-errs; !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("command: %v", err)
		}
		takeHeld(t, ch)
	}
	wantPending(t, "a request beyond the bound", c.Command(context.Background(), 2, asdu.SingleCommand{IOA: 1000}))
}

// The wait of a repeated attempt for the earlier one's answer ends with
// the caller's context and with Close; the request returns the error of
// the attempt that failed.
func TestRetryWaitEnds(t *testing.T) {
	for _, closing := range []bool{false, true} {
		addr, ch := heldStation(t)
		waiting := make(chan struct{}, 1)
		c := dialHeld(t, addr, WithRequestTimeout(100*time.Millisecond), WithAbandonTimeout(time.Minute),
			WithRetry(Retry{Attempts: 3, Backoff: 10 * time.Millisecond}),
			withFailpoint(func(name string) {
				if name == "retry-waits" {
					select {
					case waiting <- struct{}{}:
					default:
					}
				}
			}))
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { _, err := c.Interrogate(ctx, 1, asdu.QOIStation); done <- err }()
		takeHeld(t, ch)
		<-waiting
		if closing {
			_ = c.Close()
		} else {
			cancel()
		}
		select {
		case err := <-done:
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("close %v: %v, want the first attempt's error", closing, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("close %v: the wait did not end", closing)
		}
		if len(ch) != 0 {
			t.Errorf("close %v: a further attempt was sent", closing)
		}
		cancel()
	}
}

// A transfer of a file and a transfer to the same file cannot be told
// apart by their answers: they are not outstanding at once. A transfer
// that ended without its answer holds both until the station refuses it.
func TestFileTransfersConflict(t *testing.T) {
	addr, ch := heldStation(t)
	c := dialHeld(t, addr, WithAbandonTimeout(time.Minute))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := c.GetFile(ctx, 1, 300, 1); done <- err }()
	h := takeHeld(t, ch)
	if err := c.PutFile(context.Background(), 1, 300, 1, []byte{1}); !errors.Is(err, iec104.ErrBusy) || errors.Is(err, iec104.ErrPending) {
		t.Errorf("PutFile while GetFile is outstanding: %v, want ErrBusy only", err)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("GetFile: %v", err)
	}
	wantPending(t, "PutFile while GetFile awaits its answer", c.PutFile(context.Background(), 1, 300, 1, []byte{1}))
	// A step of the transfer is counted; the refusal releases it.
	_ = h.s.Send(h.s.Context(), asdu.New(asdu.CauseFileTransfer, 1, asdu.FileReady{IOA: 300, Name: 1, Length: 1}))
	refusal := asdu.New(asdu.CauseUnknownIOA, 1, asdu.FileCall{IOA: 300, Name: 1})
	refusal.Negative = true
	_ = h.s.Send(h.s.Context(), refusal)
	testutil.Eventually(t, "the refusal", func() bool { return waitingExchanges(c) == 0 })
	if c.StaleDropped() != 2 {
		t.Errorf("StaleDropped %d, want 2", c.StaleDropped())
	}
}

// A directory call that ended without its answer is released by the last
// entry of the directory, or by the station's refusal of the call.
func TestEndedDirectoryCall(t *testing.T) {
	addr, ch := heldStation(t)
	c := dialHeld(t, addr, WithAbandonTimeout(time.Minute))
	entry := func(h heldReq, status uint8) {
		_ = h.s.Send(h.s.Context(), asdu.New(asdu.CauseRequest, 1, asdu.FileDirectoryEntry{IOA: 300, Name: 1, Length: 1, Status: status}))
	}
	for _, refuse := range []bool{false, true} {
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		_, err := c.ListFiles(ctx, 1, 0)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("ListFiles: %v", err)
		}
		h := takeHeld(t, ch)
		_ = h.s.Confirm(h.req) // a mirror that says nothing
		entry(h, 0)
		if refuse {
			_ = h.s.Negative(h.req)
		} else {
			entry(h, asdu.FileLastOfDirectory)
		}
		testutil.Eventually(t, "released", func() bool { return waitingExchanges(c) == 0 })
	}
	if c.StaleDropped() != 6 {
		t.Errorf("StaleDropped %d, want 6", c.StaleDropped())
	}
}

// recorder records what the state and ended handlers are told, in order.
type recorder struct {
	mu     sync.Mutex
	calls  []string
	ended  []telecontrol.Ended
	states []error // the errors told with a state
	logs   bytes.Buffer
}

func (r *recorder) options() []Option {
	return []Option{
		WithEndedHandler(func(e telecontrol.Ended) {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.calls = append(r.calls, "ended "+e.Request.Type.String())
			r.ended = append(r.ended, e)
		}),
		WithStateHandler(func(s iec104.State, err error) {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.calls = append(r.calls, s.String())
			if err != nil {
				r.states = append(r.states, err)
			}
		}),
		WithLogger(iec60870.NewStdLogger(log.New(r, "", 0))),
	}
}

func (r *recorder) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.logs.Write(p)
}

// endedEvents returns the events told so far, once there are n.
func (r *recorder) endedEvents(t *testing.T, n int) []telecontrol.Ended {
	t.Helper()
	testutil.Eventually(t, "ended handler", func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return len(r.ended) >= n
	})
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]telecontrol.Ended(nil), r.ended...)
}

func (r *recorder) snapshot() (calls []string, states []error, logs string) {
	lane.Settle() // the Logger and Metrics run on lanes
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.calls...), append([]error(nil), r.states...), r.logs.String()
}

// When the abandon timeout of a command that ended without its
// confirmation passes, the client ends the connection the command was
// sent on, as a lost one: the ended handler is told the command's outcome
// is unknown, then the state handler of the end, and the client connects
// anew. What the station sends on the old connection afterwards reaches
// no request on the new one.
func TestOverdueAnswerEndsTheConnection(t *testing.T) {
	addr, ch := heldStation(t)
	r := &recorder{}
	c := dialHeld(t, addr, append(r.options(), WithAbandonTimeout(100*time.Millisecond),
		WithReconnect(Reconnect{MinDelay: 5 * time.Millisecond, MaxDelay: 10 * time.Millisecond}))...)
	old := abandonCommand(t, c, ch, 1, 5)
	e := r.endedEvents(t, 1)[0]
	if e.Request.Type != asdu.C_SC_NA_1 || e.Request.CommonAddr != 1 || e.Request.First().Address() != 5 || e.Late != nil ||
		!errors.Is(e.Err, iec104.ErrAnswerOverdue) || !errors.Is(e.Err, iec104.ErrConnectionLost) {
		t.Errorf("ended handler told %+v, want the command with its outcome unknown", e)
	}
	testutil.Eventually(t, "reconnected", func() bool {
		calls, _, _ := r.snapshot()
		started := 0
		for _, call := range calls {
			if call == iec104.StateStarted.String() {
				started++
			}
		}
		return started == 2 && c.State() == iec104.StateStarted
	})
	calls, states, logs := r.snapshot()
	if len(states) == 0 || !errors.Is(states[0], iec104.ErrAnswerOverdue) {
		t.Errorf("state handler told %v, want the end of the connection with ErrAnswerOverdue", states)
	}
	if i := slices.Index(calls, "ended C_SC_NA_1"); i < 0 || i+1 >= len(calls) || calls[i+1] != iec104.StateConnecting.String() {
		t.Errorf("calls %v, want the ended command told before the end of its connection", calls)
	}
	if !strings.Contains(logs, "overdue") {
		t.Errorf("not logged:\n%s", logs)
	}
	if n := c.StaleTimeouts(); n != 1 {
		t.Errorf("StaleTimeouts %d, want 1", n)
	}

	// The station confirms the first command, late, on the old connection;
	// the next command goes out on the new one and takes its own answer.
	_ = old.s.Confirm(old.req)
	done := make(chan error, 1)
	go func() { done <- c.Command(context.Background(), 1, asdu.SingleCommand{IOA: 5}) }()
	next := takeHeld(t, ch)
	if next.s == old.s {
		t.Fatal("the next command went out on the old connection")
	}
	_ = next.s.Negative(next.req)
	var neg *iec104.NegativeError
	if err := <-done; !errors.As(err, &neg) {
		t.Errorf("next command: %v, want the station's refusal", err)
	}
	if n := c.StaleDropped(); n != 0 {
		t.Errorf("StaleDropped %d, want 0: nothing arrives on an ended connection", n)
	}
}

// A command whose confirmation arrives within the abandon timeout is told
// late, with its confirmation, and its connection goes on.
func TestAnsweredInTimeKeepsTheConnection(t *testing.T) {
	addr, ch := heldStation(t)
	r := &recorder{}
	c := dialHeld(t, addr, append(r.options(), WithAbandonTimeout(200*time.Millisecond))...)
	h := abandonCommand(t, c, ch, 1, 5)
	_ = h.s.Confirm(h.req)
	e := r.endedEvents(t, 1)[0]
	if e.Request.First().Address() != 5 || e.Late == nil || e.Late.Cause != asdu.CauseActivationCon || e.Err != nil {
		t.Errorf("ended handler told %+v, want the command with its late confirmation", e)
	}
	time.Sleep(300 * time.Millisecond) // past the abandon timeout
	if n, s := c.StaleTimeouts(), c.State(); n != 0 || s != iec104.StateStarted {
		t.Errorf("StaleTimeouts %d, state %s; want 0 and the connection started", n, s)
	}
	if _, states, _ := r.snapshot(); len(states) != 0 {
		t.Errorf("the connection ended: %v", states)
	}
	go func() { _ = c.Command(context.Background(), 1, asdu.SingleCommand{IOA: 6}) }()
	if next := takeHeld(t, ch); next.s != h.s {
		t.Error("the next command went out on another connection")
	} else {
		_ = next.s.Confirm(next.req)
	}
}

// Close during the abandon timeout releases the command, which the ended
// handler is told of before "disconnected"; the timer ends nothing.
func TestCloseDuringAbandonTimeout(t *testing.T) {
	addr, ch := heldStation(t)
	r := &recorder{}
	c := dialHeld(t, addr, append(r.options(), WithAbandonTimeout(100*time.Millisecond))...)
	abandonCommand(t, c, ch, 1, 5)
	_ = c.Close()
	e := r.endedEvents(t, 1)[0]
	if e.Late != nil || !errors.Is(e.Err, iec104.ErrClosed) {
		t.Errorf("ended handler told %+v, want the command released by Close", e)
	}
	time.Sleep(200 * time.Millisecond) // past the abandon timeout
	calls, states, _ := r.snapshot()
	if n := len(calls); n < 2 || calls[n-2] != "ended C_SC_NA_1" || calls[n-1] != iec104.StateDisconnected.String() {
		t.Errorf("calls %v, want the ended command, then disconnected", calls)
	}
	if len(states) != 0 || c.StaleTimeouts() != 0 {
		t.Errorf("states %v, StaleTimeouts %d after Close", states, c.StaleTimeouts())
	}
}

// The late answer and the end of the connection tell the ended handler of
// the requests they release; the end of the started period releases none.
func TestEndedHandlerToldOfReleases(t *testing.T) {
	addr, ch := heldStation(t)
	r := &recorder{}
	c := dialHeld(t, addr, append(r.options(), WithAbandonTimeout(time.Minute))...)
	on := abandonCommand(t, c, ch, 1, 5)
	if err := c.StopDT(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := c.StartDT(context.Background()); err != nil {
		t.Fatal(err)
	}
	_ = on.s.Confirm(on.req)
	if e := r.endedEvents(t, 1)[0]; e.Late == nil || e.Err != nil {
		t.Errorf("confirmation in the next started period: %+v", e)
	}
	h := abandonCommand(t, c, ch, 1, 6)
	_ = h.s.Close()
	if e := r.endedEvents(t, 2)[1]; e.Request.First().Address() != 6 || e.Late != nil || !errors.Is(e.Err, iec104.ErrConnectionLost) {
		t.Errorf("at the end of the connection: %+v", e)
	}
}

// TestOverdueAfterRelease: a timer that fired while the exchange was being
// released does nothing; the connection stays up and nothing is counted.
func TestOverdueAfterRelease(t *testing.T) {
	c := &Client{}
	c.overdue(&exchange{})
	if n := c.StaleTimeouts(); n != 0 {
		t.Errorf("StaleTimeouts = %d, want 0", n)
	}
}

// TestAwaitReconnect: the next attempt of a retried request waits for the
// reconnect after the connection of the previous attempt was ended, bounded
// by the request timeout and Close.
func TestAwaitReconnect(t *testing.T) {
	newClient := func() *Client {
		o := defaultOptions()
		o.requestTimeout = 20 * time.Millisecond
		return &Client{opts: o, closeCh: make(chan struct{}), back: make(chan struct{})}
	}
	t.Run("connection not ended", func(t *testing.T) {
		c := newClient()
		c.back = nil
		if !c.awaitReconnect(t.Context()) {
			t.Error("awaitReconnect = false, want true")
		}
	})
	t.Run("reconnected", func(t *testing.T) {
		c := newClient()
		c.reconnected()
		if !c.awaitReconnect(t.Context()) {
			t.Error("awaitReconnect = false, want true")
		}
	})
	t.Run("not back within the request timeout", func(t *testing.T) {
		c := newClient()
		start := time.Now()
		if !c.awaitReconnect(t.Context()) {
			t.Error("awaitReconnect = false, want true: the attempt goes on and fails as not connected")
		}
		if d := time.Since(start); d < 20*time.Millisecond {
			t.Errorf("returned after %s, before the request timeout", d)
		}
	})
	t.Run("closed", func(t *testing.T) {
		c := newClient()
		c.opts.requestTimeout = time.Minute
		go func() {
			c.mu.Lock()
			c.closed = true
			c.mu.Unlock()
			close(c.closeCh)
		}()
		if c.awaitReconnect(t.Context()) {
			t.Error("awaitReconnect = true after Close, want false")
		}
	})
	t.Run("context ended", func(t *testing.T) {
		c := newClient()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if c.awaitReconnect(ctx) {
			t.Error("awaitReconnect = true with an ended context, want false")
		}
	})
}

// In a Group, a request that ended without its answer stays held on the
// connection it was sent on when a switchover leaves that connection: the
// new active connection takes no answer of it, and when its abandon
// timeout passes the connection left, now a standby, ends and is
// established again.
func TestGroupSwitchoverKeepsEndedRequestsWithTheirConnection(t *testing.T) {
	addrA, chA := heldStation(t)
	addrB, chB := heldStation(t)
	stations := map[string]chan heldReq{addrA: chA, addrB: chB}
	r := &recorder{}
	g, err := NewGroup([]string{addrA, addrB}, append(r.options(), WithParams(testutil.Params()),
		WithAbandonTimeout(300*time.Millisecond),
		WithReconnect(Reconnect{MinDelay: 10 * time.Millisecond, MaxDelay: 50 * time.Millisecond}))...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.Close() })
	ctx := context.Background()
	if err := g.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	left := g.Active()
	testutil.Eventually(t, "standby established", func() bool {
		for _, c := range g.Clients() {
			if c != left && c.State() != iec104.StateStopped {
				return false
			}
		}
		return true
	})

	short, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	err = g.Command(short, 1, asdu.SingleCommand{IOA: 5, Value: true})
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("command: %v, want DeadlineExceeded", err)
	}
	takeHeld(t, stations[left.Addr()])
	if err := g.Switchover(ctx); err != nil {
		t.Fatal(err)
	}
	active := g.Active()
	if active == left {
		t.Fatal("the switchover left the active connection as it was")
	}
	if n := waitingExchanges(left); n != 1 {
		t.Errorf("%d requests held on the connection left, want 1", n)
	}

	done := make(chan error, 1)
	go func() { done <- g.Command(ctx, 1, asdu.SingleCommand{IOA: 5, Value: true}) }()
	h := takeHeld(t, stations[active.Addr()])
	_ = h.s.Confirm(h.req)
	if err := <-done; err != nil {
		t.Errorf("the same command on the new active connection: %v", err)
	}

	if e := r.endedEvents(t, 1)[0]; e.Late != nil || !errors.Is(e.Err, iec104.ErrAnswerOverdue) {
		t.Errorf("ended handler: %+v, want ErrAnswerOverdue", e)
	}
	if left.StaleTimeouts() != 1 || active.StaleTimeouts() != 0 {
		t.Errorf("StaleTimeouts: connection left %d, active %d", left.StaleTimeouts(), active.StaleTimeouts())
	}
	testutil.Eventually(t, "the connection left established again", func() bool { return left.State() == iec104.StateStopped && waitingExchanges(left) == 0 })
	if g.Active() != active {
		t.Error("the end of the connection left changed the active one")
	}
}

// Without WithReconnect the client stays disconnected after an overdue
// answer ended its connection: the state handler and the requests that
// follow carry ErrAnswerOverdue, which tells this end from a lost
// connection, until the next connection.
func TestOverdueAnswerWithoutReconnect(t *testing.T) {
	addr, ch := heldStation(t)
	r := &recorder{}
	c := dialHeld(t, addr, append(r.options(), WithAbandonTimeout(100*time.Millisecond))...)
	abandonCommand(t, c, ch, 1, 5)
	testutil.Eventually(t, "disconnected", func() bool { return c.State() == iec104.StateDisconnected })
	// The state handler is told after the state changed, on the client's
	// own goroutine.
	testutil.Eventually(t, "the state handler told of the end with ErrAnswerOverdue", func() bool {
		_, states, _ := r.snapshot()
		return len(states) > 0 && errors.Is(states[len(states)-1], iec104.ErrAnswerOverdue)
	})
	err := c.Command(context.Background(), 1, asdu.SingleCommand{IOA: 6})
	if !errors.Is(err, iec104.ErrNotConnected) || !errors.Is(err, iec104.ErrAnswerOverdue) || !errors.Is(err, iec104.ErrConnectionLost) {
		t.Errorf("request after the end: %v, want ErrNotConnected wrapping the overdue answer", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.StopDT(ctx); err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
	if err := c.Command(context.Background(), 1, asdu.SingleCommand{IOA: 6}); errors.Is(err, iec104.ErrAnswerOverdue) {
		t.Errorf("request after a new connection and Close: %v, still wraps the earlier end", err)
	}
}
