// SPDX-License-Identifier: MIT

package client

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"
	iec104 "github.com/otfabric/go-iec60870-5/iec104"
	"github.com/otfabric/go-iec60870-5/iec104/internal/testutil"
	"github.com/otfabric/go-iec60870-5/iec104/server"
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

// The end of the started period and the loss of the connection release
// the requests that ended without their answers: none follows.
func TestEndedRequestsReleasedWithTheirConnection(t *testing.T) {
	addr, ch := heldStation(t)
	c := dialHeld(t, addr, WithAbandonTimeout(time.Minute))
	abandonCommand(t, c, ch, 1, 5)
	if err := c.StopDT(context.Background()); err != nil {
		t.Fatal(err)
	}
	testutil.Eventually(t, "released at STOPDT", func() bool { return waitingExchanges(c) == 0 })
	if err := c.StartDT(context.Background()); err != nil {
		t.Fatal(err)
	}
	h := abandonCommand(t, c, ch, 1, 6)
	_ = h.s.Close()
	testutil.Eventually(t, "released with the connection", func() bool { return waitingExchanges(c) == 0 })
	if c.StaleTimeouts() != 0 || c.StaleDropped() != 0 {
		t.Errorf("StaleTimeouts %d, StaleDropped %d", c.StaleTimeouts(), c.StaleDropped())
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
