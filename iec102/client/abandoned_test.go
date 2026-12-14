// SPDX-License-Identifier: MIT

package client

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/otfabric/go-iec60870-5/ft12"
	"github.com/otfabric/go-iec60870-5/iec102"
	"github.com/otfabric/go-iec60870-5/link"
)

// gap in an answer script is a poll the station answers without data, as
// a station that is still building the answer does.
var gap = []byte(nil)

// scripted answers the n-th read (from 1) with script(n, read): the
// octets of the ASDUs to queue, gap for a poll answered without data.
// After the script, polls are answered without data.
type scripted struct {
	t      *testing.T
	script func(n int, q iec102.Read) [][]byte

	mu    sync.Mutex
	reads int
	queue [][]byte
}

func (s *scripted) UserData(data []byte, _ bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, err := iec102.Decode(data, iec102.Params{})
	if err != nil {
		s.t.Error(err)
		return false
	}
	s.reads++
	s.queue = append(s.queue, s.script(s.reads, a.Body.(iec102.Read))...)
	return true
}

func (s *scripted) Class1() []byte  { return nil }
func (s *scripted) HasClass1() bool { return false }
func (s *scripted) Reset(bool)      {}
func (s *scripted) Class2() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.queue) == 0 {
		return nil
	}
	b := s.queue[0]
	s.queue = s.queue[1:]
	return b
}

func (s *scripted) readsSeen() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reads
}

// hour is the time of period h (hours of 2024-03-01).
func hour(h int) iec102.TimeA {
	return iec102.TimeAOf(time.Date(2024, 3, 1, h, 0, 0, 0, time.UTC), nil)
}

// readOf asks for record 11 from hour from to hour to.
func readOf(from, to int) iec102.Read {
	return iec102.Read{T: iec102.C_CI_NU_2, First: 1, Last: 1, From: hour(from), To: hour(to)}
}

// answer builds the station's answer to q: the confirmation, the periods
// with value v at hour h for each (h, v) pair, and the termination unless
// open; gaps are placed before the period at the indexes in gapsAt.
func answer(t *testing.T, q iec102.Read, periods [][2]int, gapsAt map[int]int, open bool) [][]byte {
	t.Helper()
	out := [][]byte{enc(t, iec102.New(iec102.CauseActivationCon, 1, 11, q))}
	for i, p := range periods {
		for range gapsAt[i] {
			out = append(out, gap)
		}
		out = append(out, enc(t, iec102.New(iec102.CauseRequest, 1, 11, iec102.IntegratedTotals{T: iec102.M_IT_TK_2,
			Time: hour(p[0]), Totals: []iec102.IntegratedTotal{{Addr: 1, Value: uint32(p[1])}}})))
	}
	if !open {
		out = append(out, enc(t, iec102.New(iec102.CauseActivationTerm, 1, 11, q)))
	}
	return out
}

// startScripted connects a client to st. When cut is set, the first
// read's context is cancelled once the client has received cut variable
// frames: the answer is abandoned at a known point.
func startScripted(t *testing.T, st *scripted, cfg Config, cut int, cancel *context.CancelFunc) *Client {
	t.Helper()
	a, b := net.Pipe()
	sec, err := link.NewSecondary(b, link.Config{FT12: ft12.Params{AddrSize: 2}}, 1, st)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	rx := 0
	cfg.LinkAddr, cfg.CommonAddr, cfg.PollInterval = 1, 1, time.Millisecond
	cfg.Link = link.Config{Timeout: 100 * time.Millisecond, Retries: 1, OnFrame: func(tx bool, f ft12.Frame) {
		if tx || f.Kind != ft12.KindVariable || cut == 0 {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if rx++; rx == cut && *cancel != nil {
			(*cancel)()
		}
	}}
	c, err := New(a, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close(); _ = sec.Close() })
	return c
}

func values(ps []iec102.IntegratedTotals) []int {
	var vs []int
	for _, p := range ps {
		vs = append(vs, int(p.Totals[0].Value))
	}
	return vs
}

// abandon runs a first read whose context ends at the frame cut has
// counted, and checks that it failed.
func abandon(t *testing.T, c *Client, ctx context.Context, q iec102.Read) {
	t.Helper()
	if got, err := c.ReadTotals(ctx, 11, q); err == nil {
		t.Fatalf("the first read completed (%v): the test did not abandon it", values(got))
	}
}

// The station is still building the first answer when the next request
// starts and answers one poll without data in the middle of it. That poll
// does not end the abandoned answer: its rest is dropped, and the next
// read returns only its own period.
func TestAbandonedAnswerWithAGapIsNotTaken(t *testing.T) {
	st := &scripted{t: t}
	st.script = func(n int, q iec102.Read) [][]byte {
		if n == 1 {
			return answer(t, q, [][2]int{{1, 1}, {2, 2}, {3, 3}, {4, 4}, {5, 5}, {6, 6}, {7, 7}, {8, 8}}, map[int]int{6: 1}, false)
		}
		return answer(t, q, [][2]int{{20, 20}}, nil, false)
	}
	var cancel context.CancelFunc
	c := startScripted(t, st, Config{}, 3, &cancel)
	ctx1, c1 := context.WithCancel(tctx(t))
	cancel = c1
	abandon(t, c, ctx1, readOf(1, 8))
	got, err := c.ReadTotals(tctx(t), 11, readOf(20, 20))
	if err != nil {
		t.Fatal(err)
	}
	if vs := values(got); len(vs) != 1 || vs[0] != 20 {
		t.Fatalf("second read returned %v, want [20] only", vs)
	}
	if c.StaleDropped() == 0 {
		t.Error("StaleDropped is 0 after dropping the rest of an answer")
	}
}

// The station paces its answer: a long pause in the middle makes the
// first request's context end. The rest of that answer, after the pause,
// is not the next read's.
func TestAbandonedAnswerPacedPastTheDeadline(t *testing.T) {
	st := &scripted{t: t}
	st.script = func(n int, q iec102.Read) [][]byte {
		if n == 1 {
			return answer(t, q, [][2]int{{1, 1}, {2, 2}, {3, 3}, {4, 4}}, map[int]int{1: 300}, false)
		}
		return answer(t, q, [][2]int{{20, 20}}, nil, false)
	}
	var none context.CancelFunc
	c := startScripted(t, st, Config{}, 0, &none)
	ctx1, c1 := context.WithTimeout(tctx(t), 30*time.Millisecond)
	defer c1()
	abandon(t, c, ctx1, readOf(1, 4))
	got, err := c.ReadTotals(tctx(t), 11, readOf(20, 20))
	if err != nil {
		t.Fatal(err)
	}
	if vs := values(got); len(vs) != 1 || vs[0] != 20 {
		t.Fatalf("second read returned %v, want [20] only", vs)
	}
}

// The next request is the same as the abandoned one: the confirmation and
// the termination of the abandoned answer mirror it too. It is answered
// only with its own answer, which the station sends after the rest of the
// first.
func TestIdenticalRequestAfterAnAbandonedOne(t *testing.T) {
	st := &scripted{t: t}
	st.script = func(n int, q iec102.Read) [][]byte {
		if n == 1 {
			return answer(t, q, [][2]int{{1, 1}, {2, 2}, {3, 3}, {4, 4}}, map[int]int{3: 1}, false)
		}
		return answer(t, q, [][2]int{{1, 101}, {2, 102}, {3, 103}, {4, 104}}, nil, false)
	}
	var cancel context.CancelFunc
	c := startScripted(t, st, Config{}, 2, &cancel)
	ctx1, c1 := context.WithCancel(tctx(t))
	cancel = c1
	abandon(t, c, ctx1, readOf(1, 4))
	got, err := c.ReadTotals(tctx(t), 11, readOf(1, 4))
	if err != nil {
		t.Fatal(err)
	}
	if vs := values(got); len(vs) != 4 || vs[0] != 101 || vs[3] != 104 {
		t.Fatalf("second read returned %v, want [101 102 103 104]", vs)
	}
}

// The abandoned answer never ends (the station lost its termination):
// the next request fails with ErrUnfinishedAnswer after the bound, is not
// sent, returns no data and is counted; the one after it is no longer
// held, and gets its own answer.
func TestUnfinishedAnswerBound(t *testing.T) {
	st := &scripted{t: t}
	st.script = func(n int, q iec102.Read) [][]byte {
		if n == 1 {
			return answer(t, q, [][2]int{{1, 1}, {2, 2}, {3, 3}}, nil, true)
		}
		return answer(t, q, [][2]int{{20, 20}}, nil, false)
	}
	var cancel context.CancelFunc
	c := startScripted(t, st, Config{RequestTimeout: 200 * time.Millisecond}, 2, &cancel)
	ctx1, c1 := context.WithCancel(tctx(t))
	cancel = c1
	abandon(t, c, ctx1, readOf(1, 3))
	got, err := c.ReadTotals(tctx(t), 11, readOf(20, 20))
	if !errors.Is(err, iec102.ErrUnfinishedAnswer) || len(got) != 0 {
		t.Fatalf("read after the abandoned one: %v, %v; want no data and ErrUnfinishedAnswer", values(got), err)
	}
	if n := st.readsSeen(); n != 1 {
		t.Errorf("the station got %d reads, want only the first", n)
	}
	if n := c.StaleTimeouts(); n != 1 {
		t.Errorf("StaleTimeouts = %d, want 1", n)
	}
	got, err = c.ReadTotals(tctx(t), 11, readOf(20, 20))
	if err != nil {
		t.Fatal(err)
	}
	if vs := values(got); len(vs) != 1 || vs[0] != 20 {
		t.Fatalf("third read returned %v, want [20] only", vs)
	}
}

// ends: the rest of an ended answer is the station's data with the
// request's own object (a mirror that neither refuses, confirms nor
// terminates) and does not end it; the termination does.
func TestEndsOfUnfinishedAnswer(t *testing.T) {
	c := &Client{}
	req := iec102.New(iec102.CauseActivation, 1, 11, iec102.Raw{Data: []byte{1, 2}})
	obj, err := req.Body.AppendTo(nil, c.cfg.Params)
	if err != nil {
		t.Fatal(err)
	}
	u := &unfinished{a: req, obj: obj, until: UntilTermination}
	data := iec102.New(iec102.CauseRequest, 1, 11, iec102.Raw{Data: []byte{1, 2}})
	if c.ends(u, data) {
		t.Error("a mirror with the cause request ends the answer")
	}
	if !c.ends(u, iec102.New(iec102.CauseActivationTerm, 1, 11, iec102.Raw{Data: []byte{1, 2}})) {
		t.Error("the termination does not end the answer")
	}
}

// A request whose own context ends while it drains an ended answer
// returns its context's error, and the ended answer stays recorded: the
// next request drains it.
func TestDrainEndsWithTheCallersContext(t *testing.T) {
	st := &scripted{t: t}
	st.script = func(n int, q iec102.Read) [][]byte {
		if n == 1 {
			return answer(t, q, [][2]int{{1, 1}, {2, 2}, {3, 3}}, nil, true)
		}
		return answer(t, q, [][2]int{{20, 20}}, nil, false)
	}
	var cancel context.CancelFunc
	c := startScripted(t, st, Config{RequestTimeout: time.Second}, 2, &cancel)
	ctx1, c1 := context.WithCancel(tctx(t))
	cancel = c1
	abandon(t, c, ctx1, readOf(1, 3))
	short, stop := context.WithTimeout(tctx(t), 100*time.Millisecond)
	defer stop()
	if _, err := c.ReadTotals(short, 11, readOf(20, 20)); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, iec102.ErrUnfinishedAnswer) {
		t.Fatalf("read whose context ends while draining: %v, want DeadlineExceeded", err)
	}
	if n := c.StaleTimeouts(); n != 0 {
		t.Errorf("StaleTimeouts = %d, want 0: the ended answer is still awaited", n)
	}
	if _, err := c.ReadTotals(tctx(t), 11, readOf(20, 20)); !errors.Is(err, iec102.ErrUnfinishedAnswer) {
		t.Fatalf("next read: %v, want ErrUnfinishedAnswer after draining up to the bound", err)
	}
}

// The abandoned answer never ends, and every request has a deadline
// shorter than the bound: the bound counts the draining of all of them, so
// that one of them fails with ErrUnfinishedAnswer once they have drained
// for RequestTimeout in all, and the request after it gets its own answer.
// Each request used to drain for its own deadline only and leave the
// answer recorded: the client never sent a request again (the IEC 102
// chaos test, seed 11).
func TestUnfinishedAnswerBoundAcrossShortRequests(t *testing.T) {
	st := &scripted{t: t}
	st.script = func(n int, q iec102.Read) [][]byte {
		if n == 1 {
			return answer(t, q, [][2]int{{1, 1}, {2, 2}, {3, 3}}, nil, true)
		}
		return answer(t, q, [][2]int{{20, 20}}, nil, false)
	}
	var cancel context.CancelFunc
	c := startScripted(t, st, Config{RequestTimeout: 300 * time.Millisecond}, 2, &cancel)
	ctx1, c1 := context.WithCancel(tctx(t))
	cancel = c1
	abandon(t, c, ctx1, readOf(1, 3))
	var bounded bool
	for i := 0; i < 20 && !bounded; i++ {
		short, stop := context.WithTimeout(tctx(t), 100*time.Millisecond)
		got, err := c.ReadTotals(short, 11, readOf(20, 20))
		stop()
		switch {
		case errors.Is(err, iec102.ErrUnfinishedAnswer):
			bounded = true
		case !errors.Is(err, context.DeadlineExceeded) || len(got) != 0:
			t.Fatalf("read %d while the abandoned answer is drained: %v, %v; want DeadlineExceeded or ErrUnfinishedAnswer", i, values(got), err)
		}
	}
	if !bounded {
		t.Fatal("no request reached the bound: the abandoned answer holds the client")
	}
	if n := c.StaleTimeouts(); n != 1 {
		t.Errorf("StaleTimeouts = %d, want 1", n)
	}
	got, err := c.ReadTotals(tctx(t), 11, readOf(20, 20))
	if err != nil {
		t.Fatal(err)
	}
	if vs := values(got); len(vs) != 1 || vs[0] != 20 {
		t.Fatalf("read after the bound returned %v, want [20] only", vs)
	}
}
