// SPDX-License-Identifier: MIT

package client

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/otfabric/go-iec60870-5/cp"
	"github.com/otfabric/go-iec60870-5/ft12"
	"github.com/otfabric/go-iec60870-5/iec103"
	"github.com/otfabric/go-iec60870-5/internal/testutil/serialline"
	"github.com/otfabric/go-iec60870-5/link"
)

// paced is protection equipment that acknowledges every request on the
// link and answers only what the test pushes, when it pushes it: a slow
// equipment, or one whose answers take long to arrive.
type paced struct {
	t    *testing.T
	reqs chan *iec103.ASDU

	mu    sync.Mutex
	queue [][]byte
}

func (p *paced) UserData(data []byte, _ bool) bool {
	a, err := iec103.Decode(data)
	if err != nil {
		p.t.Error(err)
		return false
	}
	p.reqs <- a
	return true
}

func (p *paced) Class2() []byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.queue) == 0 {
		return nil
	}
	b := p.queue[0]
	p.queue = p.queue[1:]
	return b
}

func (*paced) Class1() []byte  { return nil }
func (*paced) HasClass1() bool { return false }
func (*paced) Reset(bool)      {}

// push queues the answers as.
func (p *paced) push(as ...*iec103.ASDU) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, a := range as {
		b, err := a.Encode()
		if err != nil {
			p.t.Fatal(err)
		}
		p.queue = append(p.queue, b)
	}
}

// request returns the next request the equipment received.
func (p *paced) request(what string) *iec103.ASDU {
	p.t.Helper()
	return within(p.t, p.reqs, what)
}

// startPaced connects a client with cfg to paced equipment; the client
// reports ended requests on the returned channel.
func startPaced(t *testing.T, cfg Config) (*Client, *paced, chan Ended) {
	t.Helper()
	a, b := serialline.Pair()
	lc := link.Config{FT12: ft12.Params{AddrSize: 1}, Timeout: 100 * time.Millisecond, Retries: 3}
	p := &paced{t: t, reqs: make(chan *iec103.ASDU, 64)}
	sec, err := link.NewSecondary(b, lc, 3, p)
	if err != nil {
		t.Fatal(err)
	}
	ended := make(chan Ended, 16)
	cfg.Link, cfg.LinkAddr, cfg.NoInitGI, cfg.NoInitTimeSync, cfg.PollInterval = lc, 3, true, true, time.Millisecond
	cfg.OnEnded = func(e Ended) { ended <- e }
	c, err := New(a, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close(); _ = sec.Close() })
	if err := c.WaitUp(tctx(t)); err != nil {
		t.Fatal(err)
	}
	return c, p, ended
}

func tctx(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// short returns a context that ends soon, for a request whose answer the
// test holds back.
func short(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	t.Cleanup(cancel)
	return ctx
}

func pending(err error) bool {
	return errors.Is(err, iec103.ErrBusy) && errors.Is(err, iec103.ErrPending)
}

func syncAnswer(at time.Time) *iec103.ASDU {
	return iec103.New(iec103.CauseTimeSync, 3, iec103.FunGlobal, iec103.InfTimeSync, iec103.TimeSync{Time: cp.At(at)})
}

// The answer to a time synchronization carries the equipment's time, not
// the request's: the answer of one that ended before it is not taken for
// the next one's. The next one waits until the late answer came, which
// reaches the Handler and OnEnded.
func TestLateTimeSyncAnswerNotTakenByNext(t *testing.T) {
	c, p, ended := startPaced(t, Config{})
	early := time.Date(2024, 3, 1, 10, 0, 0, 0, time.UTC)
	later := early.Add(time.Hour)
	if _, err := c.ClockSync(short(t), early); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("first synchronization: %v, want DeadlineExceeded", err)
	}
	p.request("the first synchronization")
	type result struct {
		at  cp.Timestamp
		err error
	}
	res := make(chan result, 1)
	go func() { at, err := c.ClockSync(tctx(t), later); res <- result{at, err} }()
	select {
	case r := <-res:
		if !pending(r.err) {
			t.Fatalf("second synchronization while the first awaited its answer: %v, want ErrBusy and ErrPending", r.err)
		}
	case <-p.reqs:
		p.push(syncAnswer(early), syncAnswer(later))
		r := within(t, res, "the second synchronization")
		t.Fatalf("a second synchronization was sent while the first awaited its answer; it returned %v, %v", r.at.Time, r.err)
	}
	p.push(syncAnswer(early))
	e := within(t, ended, "the late answer")
	if e.Late == nil || !e.Late.Body.(iec103.TimeSync).Time.Equal(early) || e.Err != nil {
		t.Fatalf("OnEnded = %+v, want the late answer", e)
	}
	go func() { at, err := c.ClockSync(tctx(t), later); res <- result{at, err} }()
	p.request("the next synchronization")
	p.push(syncAnswer(later))
	if r := within(t, res, "the next synchronization"); r.err != nil || !r.at.Equal(later) {
		t.Fatalf("next synchronization: %v, %v; want its own answer", r.at.Time, r.err)
	}
	if c.StaleDropped() != 1 {
		t.Errorf("StaleDropped = %d, want 1", c.StaleDropped())
	}
}

func measurand(v int16) *iec103.ASDU {
	return iec103.New(iec103.CauseGI, 3, iec103.FunDistance, 144, iec103.Measurands{Values: []iec103.MEA{{Raw: v}}})
}

func giEnd(scn uint8) *iec103.ASDU {
	return iec103.New(iec103.CauseGITermination, 3, iec103.FunGlobal, iec103.InfGIEnd, iec103.GITermination{SCN: scn})
}

func values(as []*iec103.ASDU) []int16 {
	var vs []int16
	for _, a := range as {
		if m, ok := a.Body.(iec103.Measurands); ok {
			vs = append(vs, m.Values[0].Raw)
		}
	}
	return vs
}

// Measurands answer a general interrogation without its scan number: what
// of the answer of one that ended before its termination comes later is
// not taken into the next one's.
func TestRestOfEndedInterrogationStaysOut(t *testing.T) {
	c, p, ended := startPaced(t, Config{})
	if _, err := c.Interrogate(short(t)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("first interrogation: %v, want DeadlineExceeded", err)
	}
	first := p.request("the first interrogation").Body.(iec103.GIInit).SCN
	type result struct {
		as  []*iec103.ASDU
		err error
	}
	res := make(chan result, 1)
	gi := func() { as, err := c.Interrogate(tctx(t)); res <- result{as, err} }
	go gi()
	select {
	case r := <-res:
		if !pending(r.err) {
			t.Fatalf("second interrogation while the first awaited its termination: %v, want ErrBusy and ErrPending", r.err)
		}
	case q := <-p.reqs:
		p.push(measurand(111), giEnd(first), measurand(222), giEnd(q.Body.(iec103.GIInit).SCN))
		r := within(t, res, "the second interrogation")
		t.Fatalf("a second interrogation was sent while the first awaited its termination; it returned %v, %v", values(r.as), r.err)
	}
	p.push(measurand(111), giEnd(first))
	if e := within(t, ended, "the late termination"); e.Late == nil || e.Late.Type != iec103.TypeGITermination {
		t.Fatalf("OnEnded = %+v, want the late termination", e)
	}
	go gi()
	scn := p.request("the next interrogation").Body.(iec103.GIInit).SCN
	p.push(measurand(222), giEnd(scn))
	if r := within(t, res, "the next interrogation"); r.err != nil || fmt.Sprint(values(r.as)) != "[222]" {
		t.Fatalf("next interrogation: %v, %v; want [222]", values(r.as), r.err)
	}
	if c.StaleDropped() != 2 {
		t.Errorf("StaleDropped = %d, want 2", c.StaleDropped())
	}
}

// What became of a command that ended before its acknowledgement is
// reported: the late acknowledgement, or no answer within AbandonTimeout.
func TestEndedCommandOutcome(t *testing.T) {
	command := func(t *testing.T, c *Client, p *paced) uint8 {
		t.Helper()
		if err := c.Command(short(t), iec103.FunDistance, 16, iec103.DPIOn); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("command: %v, want DeadlineExceeded", err)
		}
		return p.request("the command").Body.(iec103.GeneralCommand).RII
	}
	t.Run("late", func(t *testing.T) {
		c, p, ended := startPaced(t, Config{})
		rii := command(t, c, p)
		p.push(iec103.New(iec103.CauseCommandNack, 3, iec103.FunDistance, 16, iec103.TimeTagged{DPI: iec103.DPIOn, SIN: rii}))
		e := within(t, ended, "the late acknowledgement")
		if e.Late == nil || e.Late.Cause != iec103.CauseCommandNack || e.Request.Type != iec103.TypeGeneralCommand {
			t.Fatalf("OnEnded = %+v, want the late acknowledgement", e)
		}
	})
	t.Run("overdue", func(t *testing.T) {
		c, p, ended := startPaced(t, Config{AbandonTimeout: 50 * time.Millisecond})
		command(t, c, p)
		e := within(t, ended, "the end of the abandon timeout")
		if e.Late != nil || !errors.Is(e.Err, iec103.ErrAnswerOverdue) || e.Request.Inf != 16 {
			t.Fatalf("OnEnded = %+v, want ErrAnswerOverdue", e)
		}
		if c.StaleTimeouts() != 1 {
			t.Errorf("StaleTimeouts = %d, want 1", c.StaleTimeouts())
		}
	})
}

// held registers a waiter of an ended request with key and id directly.
func held(c *Client, key string, id int) *waiter {
	c.mu.Lock()
	defer c.mu.Unlock()
	w := &waiter{match: func(*iec103.ASDU) bool { return false }, ch: make(chan *iec103.ASDU, 1), down: c.downCh,
		key: key, id: id, ends: anyAnswer, held: true, deadline: time.Now().Add(time.Hour), gone: make(chan struct{}),
		req: iec103.New(iec103.CauseGeneralCommand, 3, iec103.FunDistance, 16, iec103.GeneralCommand{DCO: iec103.DPIOn})}
	c.waiters[w] = struct{}{}
	return w
}

// A request of the same kind as one in progress is busy; as one that
// ended and is held, pending as well; and while MaxAbandoned ended ones
// are held, every request is.
func TestEndedRequestsConflictAndBound(t *testing.T) {
	c, _, _ := startPaced(t, Config{})
	live, err := c.watch("k", func(*iec103.ASDU) bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.watch("k", nil); !errors.Is(err, iec103.ErrBusy) || errors.Is(err, iec103.ErrPending) {
		t.Errorf("request of a kind in progress: %v, want ErrBusy only", err)
	}
	c.unwatch(live)
	held(c, "k", -1)
	if _, err := c.watch("k", nil); !pending(err) {
		t.Errorf("request of a kind held: %v, want ErrBusy and ErrPending", err)
	}
	for range MaxAbandoned - 1 {
		held(c, "", -1)
	}
	if _, err := c.watch("", nil); !pending(err) {
		t.Errorf("request while %d ended ones are held: %v, want ErrBusy and ErrPending", MaxAbandoned, err)
	}
}

// The RII or scan number of a held request is not given to a new one: its
// late answer would be taken for the new one's.
func TestHeldIDNotReused(t *testing.T) {
	c, _, _ := startPaced(t, Config{})
	c.mu.Lock()
	next := c.counter + 1
	c.mu.Unlock()
	held(c, "", int(next))
	if got := c.next(); got == next {
		t.Errorf("next() = %d, the id of a held request", got)
	}
}

// reinit is paced equipment on a line whose direction to the equipment
// can be cut: the link goes down, and is initialized again once the line
// is restored. The client has cfg and reports its link states on the
// returned channel.
type reinit struct {
	c      *Client
	p      *paced
	line   *serialline.Line
	ended  chan Ended
	states chan iec103.State
}

func startReinit(t *testing.T, cfg Config) *reinit {
	t.Helper()
	line := serialline.New(1, serialline.Faults{Drop: 1}, serialline.Faults{})
	line.Calm(true)
	lc := link.Config{FT12: ft12.Params{AddrSize: 1}, Timeout: 50 * time.Millisecond, Retries: 1}
	r := &reinit{p: &paced{t: t, reqs: make(chan *iec103.ASDU, 64)}, line: line,
		ended: make(chan Ended, 16), states: make(chan iec103.State, 64)}
	sec, err := link.NewSecondary(line.B, lc, 3, r.p)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Link, cfg.LinkAddr, cfg.PollInterval, cfg.RetryInterval = lc, 3, time.Millisecond, 10*time.Millisecond
	cfg.OnEnded = func(e Ended) { r.ended <- e }
	cfg.OnState = func(s iec103.State, _ error) { r.states <- s }
	if r.c, err = New(line.A, cfg); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.c.Close(); _ = sec.Close() })
	r.state(t, iec103.StateUp)
	return r
}

// state waits for the link state s.
func (r *reinit) state(t *testing.T, s iec103.State) {
	t.Helper()
	for within(t, r.states, "link state "+s.String()) != s {
	}
}

// bounce takes the link down and initializes it again.
func (r *reinit) bounce(t *testing.T) {
	t.Helper()
	r.line.Calm(false)
	r.state(t, iec103.StateDown)
	r.line.Calm(true)
	r.state(t, iec103.StateUp)
}

// The equipment may still answer a request once the link went down and
// was initialized again. A request that ended before its answer stays
// held across that: its late answer is not taken for the next request of
// its kind.
func TestEndedHeldAcrossLinkReinit(t *testing.T) {
	r := startReinit(t, Config{NoInitGI: true, NoInitTimeSync: true})
	early := time.Date(2024, 3, 1, 10, 0, 0, 0, time.UTC)
	later := early.Add(time.Hour)
	if _, err := r.c.ClockSync(short(t), early); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("first synchronization: %v, want DeadlineExceeded", err)
	}
	r.p.request("the first synchronization")
	r.bounce(t)
	type result struct {
		at  cp.Timestamp
		err error
	}
	res := make(chan result, 1)
	go func() { at, err := r.c.ClockSync(tctx(t), later); res <- result{at, err} }()
	select {
	case got := <-res:
		if !pending(got.err) {
			t.Fatalf("synchronization after the link came up again: %v, want ErrBusy and ErrPending", got.err)
		}
	case <-r.p.reqs:
		r.p.push(syncAnswer(early), syncAnswer(later))
		got := within(t, res, "the second synchronization")
		t.Fatalf("a second synchronization was sent while the first awaited its answer; it returned %v, %v", got.at.Time, got.err)
	}
	r.p.push(syncAnswer(early))
	if e := within(t, r.ended, "the late answer"); e.Late == nil || !e.Late.Body.(iec103.TimeSync).Time.Equal(early) {
		t.Fatalf("OnEnded = %+v, want the late answer", e)
	}
	go func() { at, err := r.c.ClockSync(tctx(t), later); res <- result{at, err} }()
	r.p.request("the next synchronization")
	r.p.push(syncAnswer(later))
	if got := within(t, res, "the next synchronization"); got.err != nil || !got.at.Equal(later) {
		t.Fatalf("next synchronization: %v, %v; want its own answer", got.at.Time, got.err)
	}
}

// A request that was sent and failed because the link went down is held
// as well: the rest of its answer may come once the link is up again.
func TestFailedByLinkDownHeld(t *testing.T) {
	r := startReinit(t, Config{NoInitGI: true, NoInitTimeSync: true})
	type result struct {
		as  []*iec103.ASDU
		err error
	}
	res := make(chan result, 1)
	gi := func() { as, err := r.c.Interrogate(tctx(t)); res <- result{as, err} }
	go gi()
	first := r.p.request("the first interrogation").Body.(iec103.GIInit).SCN
	r.line.Calm(false)
	r.state(t, iec103.StateDown)
	if got := within(t, res, "the first interrogation"); !errors.Is(got.err, iec103.ErrLinkDown) {
		t.Fatalf("first interrogation: %v, want ErrLinkDown", got.err)
	}
	r.line.Calm(true)
	r.state(t, iec103.StateUp)
	go gi()
	select {
	case got := <-res:
		if !pending(got.err) {
			t.Fatalf("interrogation after the link came up again: %v, want ErrBusy and ErrPending", got.err)
		}
	case q := <-r.p.reqs:
		r.p.push(measurand(111), giEnd(first), measurand(222), giEnd(q.Body.(iec103.GIInit).SCN))
		got := within(t, res, "the second interrogation")
		t.Fatalf("a second interrogation was sent while the first awaited its termination; it returned %v, %v", values(got.as), got.err)
	}
	r.p.push(measurand(111), giEnd(first))
	if e := within(t, r.ended, "the late termination"); e.Late == nil || e.Late.Type != iec103.TypeGITermination {
		t.Fatalf("OnEnded = %+v, want the late termination", e)
	}
	go gi()
	scn := r.p.request("the next interrogation").Body.(iec103.GIInit).SCN
	r.p.push(measurand(222), giEnd(scn))
	if got := within(t, res, "the next interrogation"); got.err != nil || fmt.Sprint(values(got.as)) != "[222]" {
		t.Fatalf("next interrogation: %v, %v; want [222]", values(got.as), got.err)
	}
}

// The general interrogation after the link is initialized again waits
// for a held one to be released, and then runs.
func TestInitInterrogationAfterHeld(t *testing.T) {
	r := startReinit(t, Config{NoInitTimeSync: true})
	r.p.push(giEnd(r.p.request("the interrogation after initialization").Body.(iec103.GIInit).SCN))
	_, err := r.c.Interrogate(short(t))
	for errors.Is(err, iec103.ErrBusy) { // until that one has returned
		time.Sleep(time.Millisecond)
		_, err = r.c.Interrogate(short(t))
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("interrogation: %v, want DeadlineExceeded", err)
	}
	first := r.p.request("the interrogation").Body.(iec103.GIInit).SCN
	r.bounce(t)
	select {
	case q := <-r.p.reqs:
		t.Fatalf("%v sent while an ended interrogation was held", q.Type)
	case <-time.After(200 * time.Millisecond):
	}
	r.p.push(giEnd(first))
	r.p.push(giEnd(r.p.request("the interrogation after the link came up again").Body.(iec103.GIInit).SCN))
}

// afterHeld runs its request again once the held one is released, and
// not when the client closed.
func TestAfterHeld(t *testing.T) {
	c, _, _ := startPaced(t, Config{})
	busy := fmt.Errorf("%w: %w", iec103.ErrBusy, iec103.ErrPending)
	calls := 0
	f := func() error {
		calls++
		if calls == 1 {
			return busy
		}
		return nil
	}
	w := held(c, "k", -1)
	done := make(chan error, 1)
	go func() { done <- c.afterHeld("k", f) }()
	c.mu.Lock()
	c.release(w)
	c.mu.Unlock()
	if err := within(t, done, "afterHeld"); err != nil || calls != 2 {
		t.Fatalf("afterHeld = %v after %d calls, want nil after 2", err, calls)
	}
	_ = c.Close()
	calls = 0
	if err := c.afterHeld("k", f); err != busy || calls != 1 {
		t.Fatalf("afterHeld after Close = %v after %d calls, want the first error after 1", err, calls)
	}
}

// An answer that arrived for a request but was not taken before it ended
// completes it when it is held: it is released at once.
func TestEndedWithItsAnswerQueued(t *testing.T) {
	c, _, ended := startPaced(t, Config{})
	w, err := c.watch("", func(*iec103.ASDU) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	w.req = iec103.New(iec103.CauseGeneralCommand, 3, iec103.FunDistance, 16, iec103.GeneralCommand{DCO: iec103.DPIOn})
	late := iec103.New(iec103.CauseCommandAck, 3, iec103.FunDistance, 16, iec103.TimeTagged{DPI: iec103.DPIOn})
	w.ch <- late
	c.settle(w, false, context.DeadlineExceeded)
	if e := within(t, ended, "the outcome"); e.Late != late {
		t.Fatalf("OnEnded = %+v, want the queued answer", e)
	}
}

// What ends a disturbance data transfer that ended before its answer: the
// end of transmission of its fault, or the single ASDU it waited for; a
// series of tags or disturbance values only an end of transmission ends.
func TestEndedTransferEnds(t *testing.T) {
	tr := &transfer{fan: 7}
	end := func(fan uint16) *iec103.ASDU {
		return iec103.New(iec103.CauseDisturbanceData, 3, 128, 0, iec103.EndOfTransmission{FAN: fan})
	}
	ready := iec103.New(iec103.CauseDisturbanceData, 3, 128, 0, iec103.TagsReady{FAN: 7})
	tags := iec103.New(iec103.CauseDisturbanceData, 3, 128, 0, iec103.Tags{FAN: 7})
	for _, tc := range []struct {
		awaiting []iec103.TypeID
		a        *iec103.ASDU
		want     bool
	}{
		{nil, end(7), true},
		{nil, end(8), false},
		{[]iec103.TypeID{iec103.TypeTagsReady}, ready, true},
		{[]iec103.TypeID{iec103.TypeTagsReady}, tags, false},
		{[]iec103.TypeID{iec103.TypeTags}, tags, false},
		{[]iec103.TypeID{iec103.TypeDisturbanceValues}, ready, false},
	} {
		tr.awaiting = tc.awaiting
		if got := tr.ends(tc.a); got != tc.want {
			t.Errorf("awaiting %v: ends(%s) = %v, want %v", tc.awaiting, tc.a, got, tc.want)
		}
	}
}

// The last ASDU of a generic answer has CONT = 0; an ASDU of another body
// ends it as well.
func TestGenericAnswerLast(t *testing.T) {
	for _, tc := range []struct {
		a    *iec103.ASDU
		want bool
	}{
		{iec103.New(iec103.CauseGenericReadValid, 3, iec103.FunGeneric, 241, iec103.GenericData{NGD: iec103.Counted{Cont: true}}), false},
		{iec103.New(iec103.CauseGenericReadValid, 3, iec103.FunGeneric, 241, iec103.GenericData{}), true},
		{iec103.New(iec103.CauseGenericReadValid, 3, iec103.FunGeneric, 243, iec103.GenericIdent{NDE: iec103.Counted{Cont: true}}), false},
		{iec103.New(iec103.CauseGenericReadValid, 3, iec103.FunGeneric, 243, iec103.GenericIdent{}), true},
		{measurand(1), true},
	} {
		if got := last(tc.a); got != tc.want {
			t.Errorf("last(%s) = %v, want %v", tc.a, got, tc.want)
		}
	}
}

// endedSoon sets cfg up for provokeEnded: OnEnded is f, and a request the
// equipment does not answer ends, and is released, soon.
func endedSoon(cfg *Config, f func(Ended)) {
	cfg.OnEnded, cfg.RequestTimeout, cfg.AbandonTimeout = f, 50*time.Millisecond, 50*time.Millisecond
}

// provokeEnded makes the client call OnEnded, configured by endedSoon,
// once its link is up: the equipment of pair does not answer a generic
// read, which ends at RequestTimeout and is released at AbandonTimeout.
func provokeEnded(t *testing.T, c *Client) {
	t.Helper()
	done := make(chan struct{})
	t.Cleanup(func() { <-done })
	go func() {
		defer close(done)
		if c.WaitUp(context.Background()) == nil {
			_, _ = c.ReadHeadings(context.Background())
		}
	}()
}

// An answer for a request whose queue is full marks it overflowed.
func TestReceiveIntoAFullQueue(t *testing.T) {
	c, _, _ := startPaced(t, Config{})
	w, err := c.watch("", func(*iec103.ASDU) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	defer c.unwatch(w)
	c.mu.Lock()
	w.ch = make(chan *iec103.ASDU) // no room
	c.mu.Unlock()
	raw, err := measurand(1).Encode()
	if err != nil {
		t.Fatal(err)
	}
	c.receive(raw)
	c.mu.Lock()
	over := w.overflow
	c.mu.Unlock()
	if !over {
		t.Error("overflow not set")
	}
}

// Time synchronizations take turns: the answer of one cannot be told from
// another's, so a concurrent one is sent only once the first has its
// answer, and each returns its own.
func TestTimeSyncsTakeTurns(t *testing.T) {
	c, p, _ := startPaced(t, Config{})
	early := time.Date(2024, 3, 1, 10, 0, 0, 0, time.UTC)
	later := early.Add(time.Hour)
	type result struct {
		at  cp.Timestamp
		err error
	}
	first, second := make(chan result, 1), make(chan result, 1)
	go func() { at, err := c.ClockSync(tctx(t), early); first <- result{at, err} }()
	p.request("the first synchronization")
	go func() { at, err := c.ClockSync(tctx(t), later); second <- result{at, err} }()
	select {
	case <-p.reqs:
		t.Fatal("a second synchronization was sent while the first awaited its answer")
	case r := <-second:
		t.Fatalf("second synchronization returned %v, %v before its turn", r.at.Time, r.err)
	case <-time.After(100 * time.Millisecond):
	}
	p.push(syncAnswer(early))
	if r := within(t, first, "the first synchronization"); r.err != nil || !r.at.Equal(early) {
		t.Fatalf("first synchronization: %v, %v", r.at.Time, r.err)
	}
	p.request("the second synchronization")
	p.push(syncAnswer(later))
	if r := within(t, second, "the second synchronization"); r.err != nil || !r.at.Equal(later) {
		t.Fatalf("second synchronization: %v, %v", r.at.Time, r.err)
	}
}

// A request waiting for its turn ends with its context, unsent, and with
// the client.
func TestTurnEnds(t *testing.T) {
	c, p, _ := startPaced(t, Config{})
	c.syncTurn <- struct{}{}
	c.listTurn <- struct{}{}
	if _, err := c.ClockSync(short(t), time.Now()); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("synchronization waiting for its turn: %v, want DeadlineExceeded", err)
	}
	if _, err := c.DisturbanceList(short(t), iec103.FunDistance); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("list waiting for its turn: %v, want DeadlineExceeded", err)
	}
	select {
	case a := <-p.reqs:
		t.Fatalf("%v sent before its turn", a.Type)
	default:
	}
	done := make(chan error, 1)
	go func() { _, err := c.ClockSync(tctx(t), time.Now()); done <- err }()
	time.Sleep(20 * time.Millisecond)
	_ = c.Close()
	if err := within(t, done, "the synchronization"); !errors.Is(err, iec103.ErrClosed) {
		t.Errorf("synchronization waiting for its turn at Close: %v, want ErrClosed", err)
	}
}

// A request that ends after the client closed, or that was released
// already, is not held.
func TestSettleAfterClose(t *testing.T) {
	c, _, _ := startPaced(t, Config{})
	w, err := c.watch("", func(*iec103.ASDU) bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
	c.settle(w, false, context.DeadlineExceeded)
	c.settle(w, false, context.DeadlineExceeded) // released already: nothing
	c.mu.Lock()
	n := len(c.waiters)
	c.mu.Unlock()
	if n != 0 {
		t.Errorf("%d waiters left after Close", n)
	}
}
