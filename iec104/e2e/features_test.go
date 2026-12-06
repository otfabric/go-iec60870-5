// SPDX-License-Identifier: MIT

package e2e_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	iec60870 "github.com/otfabric/go-iec60870-5"

	"github.com/otfabric/go-iec60870-5/asdu"
	iec104 "github.com/otfabric/go-iec60870-5/iec104"
	"github.com/otfabric/go-iec60870-5/iec104/apci"
	"github.com/otfabric/go-iec60870-5/iec104/client"
	"github.com/otfabric/go-iec60870-5/iec104/internal/station"
	"github.com/otfabric/go-iec60870-5/iec104/internal/testutil"
	"github.com/otfabric/go-iec60870-5/iec104/server"
	"github.com/otfabric/go-iec60870-5/internal/lane"
)

// errBox collects errors reported from callbacks.
type errBox struct {
	mu   sync.Mutex
	errs []error
}

func (b *errBox) add(err error) {
	b.mu.Lock()
	b.errs = append(b.errs, err)
	b.mu.Unlock()
}

// has reports whether one of the collected errors is target.
func (b *errBox) has(target error) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, err := range b.errs {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}

// states records the state changes of one side of a connection.
type states struct {
	mu      sync.Mutex
	seen    []string
	changed chan struct{} // signalled after every entry, made on first use
}

func (s *states) add(state iec104.State, err error) {
	s.mu.Lock()
	entry := state.String()
	if err != nil {
		entry += "!"
	}
	s.seen = append(s.seen, entry)
	ch := s.signal()
	s.mu.Unlock()
	select {
	case ch <- struct{}{}:
	default:
	}
}

// signal returns the channel add signals; the caller holds mu.
func (s *states) signal() chan struct{} {
	if s.changed == nil {
		s.changed = make(chan struct{}, 1)
	}
	return s.changed
}

// waitFor waits until cond holds for the states so far, as String gives
// them.
func (s *states) waitFor(t *testing.T, what string, cond func(states string) bool) {
	t.Helper()
	deadline := time.NewTimer(30 * time.Second)
	defer deadline.Stop()
	for !cond(s.String()) {
		s.mu.Lock()
		ch := s.signal()
		s.mu.Unlock()
		select {
		case <-ch:
		case <-deadline.C:
			t.Fatalf("timed out waiting for %s: %s", what, s.String())
		}
	}
}

func (s *states) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Join(s.seen, " ")
}

// counters implements every metrics interface.
type counters struct {
	testutil.Metrics
	requests, done, failed, retries, handled atomic.Int64
}

func (c *counters) OnRequest(net.Addr, asdu.TypeID, asdu.CommonAddr) { c.requests.Add(1) }
func (c *counters) OnRequestDone(_ net.Addr, _ asdu.TypeID, _ asdu.CommonAddr, _ time.Duration, err error) {
	c.done.Add(1)
	if err != nil {
		c.failed.Add(1)
	}
}
func (c *counters) OnRetry(net.Addr, asdu.TypeID, asdu.CommonAddr, int, error) { c.retries.Add(1) }
func (c *counters) OnHandled(net.Addr, asdu.TypeID, asdu.Cause, time.Duration) { c.handled.Add(1) }

// syncBuffer is a log sink both sides can write to.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	lane.Settle() // the Logger and Metrics run on lanes
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// The state callbacks, the log and the metrics of both sides tell the same
// story about one connection.
func TestStatesLogsAndMetrics(t *testing.T) {
	var srvStates, cliStates states
	var sessionEnd errBox
	srvLog, cliLog := &syncBuffer{}, &syncBuffer{}
	srvM, cliM := &counters{}, &counters{}
	debug := &slog.HandlerOptions{Level: slog.LevelDebug}
	l := start(t, []server.Option{
		server.WithStateHandler(func(_ *server.Session, s iec104.State, err error) {
			if err != nil {
				sessionEnd.add(err)
			}
			srvStates.add(s, err)
		}),
		server.WithLogger(iec60870.NewSlogLogger(slog.NewTextHandler(srvLog, debug))),
		server.WithMetrics(srvM),
	},
		client.WithStateHandler(cliStates.add),
		client.WithLogger(iec60870.NewSlogLogger(slog.NewTextHandler(cliLog, debug))),
		client.WithMetrics(cliM),
		client.WithAutoStart(false))
	ctx := context.Background()
	c := l.dial(t)
	if err := c.StartDT(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Interrogate(ctx, l.ca, asdu.QOIStation); err != nil {
		t.Fatal(err)
	}
	if err := c.Command(ctx, l.ca, asdu.SingleCommand{IOA: 999}); err == nil {
		t.Fatal("command to an unknown object succeeded")
	}
	if err := c.StopDT(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	srvStates.waitFor(t, "the end of the session at the station", func(s string) bool { return strings.Contains(s, "disconnected") })

	// The controlling station hung up: for the station that is a lost
	// connection; for the client, which closed it, there is no error.
	if got, want := srvStates.String(), "stopped started stopped disconnected!"; got != want {
		t.Errorf("station states: %s, want %s", got, want)
	}
	if !sessionEnd.has(iec104.ErrConnectionLost) {
		t.Errorf("the session ended with %v, want ErrConnectionLost", sessionEnd.errs)
	}
	if got := cliStates.String(); !strings.HasSuffix(got, "stopped started stopped disconnected") {
		t.Errorf("client states: %s", got)
	}

	// Every frame one side sent, the other received.
	testutil.Eventually(t, "both sides counted the disconnect", func() bool {
		_, d1, _, _, _ := srvM.Snapshot()
		_, d2, _, _, _ := cliM.Snapshot()
		return d1 == 1 && d2 == 1
	})
	sc, _, ssent, srecv, sbad := srvM.Snapshot()
	cc, _, csent, crecv, cbad := cliM.Snapshot()
	if sc != 1 || cc != 1 || ssent != crecv || csent != srecv || sbad+cbad != 0 || ssent == 0 || csent == 0 {
		t.Errorf("frames: station sent %d received %d, client sent %d received %d; connects %d/%d, bad %d/%d",
			ssent, srecv, csent, crecv, sc, cc, sbad, cbad)
	}
	if r, d, f := cliM.requests.Load(), cliM.done.Load(), cliM.failed.Load(); r != 2 || d != 2 || f != 1 {
		t.Errorf("client requests: %d begun, %d done, %d failed; want 2, 2, 1", r, d, f)
	}
	if h := srvM.handled.Load(); h != 2 {
		t.Errorf("station handled %d ASDUs, want 2", h)
	}
	for name, log := range map[string]string{"station": srvLog.String(), "client": cliLog.String()} {
		if !strings.Contains(log, "level=") || strings.Count(log, "\n") < 3 {
			t.Errorf("%s log:\n%s", name, log)
		}
	}
}

// Requests that only read are repeated when the station does not answer;
// commands never are.
func TestRetry(t *testing.T) {
	var reads, commands atomic.Int64
	_, addr := serve(t, server.HandlerFunc(func(s *server.Session, req *asdu.ASDU) {
		switch req.Type {
		case asdu.C_RD_NA_1:
			if reads.Add(1) < 3 {
				return // lost in the station
			}
			_ = s.Send(s.Context(), asdu.New(asdu.CauseRequest, req.CommonAddr, asdu.MeasuredScaled{IOA: req.First().Address(), Value: 42}))
		case asdu.C_IC_NA_1:
			// Confirmed, never terminated.
			_ = s.Confirm(req)
		default:
			commands.Add(1)
		}
	}))
	// An unanswered attempt ends its connection when its abandon timeout
	// (the request timeout) passes: the client connects anew, and an
	// attempt that finds it reconnecting is retried as well.
	m := &counters{}
	again := client.WithReconnect(client.Reconnect{MinDelay: 5 * time.Millisecond, MaxDelay: 10 * time.Millisecond})
	c := connect(t, addr, client.WithMetrics(m), client.WithRequestTimeout(150*time.Millisecond), again,
		client.WithRetry(client.Retry{Attempts: 50, Backoff: 10 * time.Millisecond, MaxBackoff: 20 * time.Millisecond}))
	ctx := context.Background()
	started := func() {
		t.Helper()
		testutil.Eventually(t, "started", func() bool { return c.State() == iec104.StateStarted })
	}

	a, err := c.Read(ctx, 1, 7)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if v, ok := a.First().(asdu.MeasuredScaled); !ok || v.Value != 42 || reads.Load() != 3 || m.retries.Load() < 2 ||
		c.StaleTimeouts() != 2 {
		t.Errorf("Read: %s after %d attempts, %d retries and %d connections ended", a, reads.Load(), m.retries.Load(),
			c.StaleTimeouts())
	}
	started()

	err = c.Command(ctx, 1, asdu.SingleCommand{IOA: 1, Value: true})
	if !errors.Is(err, context.DeadlineExceeded) || commands.Load() != 1 {
		t.Errorf("unanswered command: %v, sent %d times; want one attempt and a deadline error", err, commands.Load())
	}

	// Every attempt of an interrogation that is never terminated fails,
	// and every one is retried up to the bound.
	m4 := &counters{}
	c4 := connect(t, addr, client.WithMetrics(m4), client.WithRequestTimeout(150*time.Millisecond), again,
		client.WithRetry(client.Retry{Attempts: 4, Backoff: 10 * time.Millisecond, MaxBackoff: 20 * time.Millisecond}))
	if _, err := c4.Interrogate(ctx, 1, asdu.QOIStation); !errors.Is(err, context.DeadlineExceeded) &&
		!errors.Is(err, iec104.ErrNotConnected) {
		t.Errorf("interrogation without termination: %v", err)
	}
	if got := m4.retries.Load(); got != 3 {
		t.Errorf("%d retries of the interrogation, want 3", got)
	}
	// The client is connected again after all of it.
	started()
	if err := c.TestLink(ctx); err != nil {
		t.Errorf("TestLink: %v", err)
	}
}

// Who may connect: the session limit, the accept filter and the redundancy
// groups.
func TestAdmission(t *testing.T) {
	ctx := context.Background()
	refused := func(t *testing.T, addr string) {
		t.Helper()
		dctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		c, err := client.Dial(dctx, addr, client.WithParams(testutil.Params()))
		if err == nil {
			_ = c.Close()
			t.Error("a connection that must be refused was established and started")
		}
	}
	t.Run("session limit", func(t *testing.T) {
		srv, addr := serve(t, &echo{}, server.WithMaxSessions(2))
		a, _ := connect(t, addr), connect(t, addr)
		refused(t, addr)
		// A place that comes free can be taken again.
		_ = a.Close()
		testutil.Eventually(t, "one session left", func() bool { return len(srv.Sessions()) == 1 })
		connect(t, addr)
	})
	t.Run("accept filter", func(t *testing.T) {
		var asked atomic.Int64
		_, addr := serve(t, &echo{}, server.WithAccept(func(remote net.Addr) bool {
			return asked.Add(1) > 1 && remote.(*net.TCPAddr).IP.IsLoopback()
		}))
		refused(t, addr)
		connect(t, addr)
	})
	t.Run("redundancy groups", func(t *testing.T) {
		_, addr := serve(t, &echo{}, server.WithRedundancyGroups(
			server.RedundancyGroup{Name: "elsewhere", Allow: []string{"192.0.2.0/24"}}))
		refused(t, addr)

		srv, addr := serve(t, &echo{}, server.WithRedundancyGroups(
			server.RedundancyGroup{Name: "elsewhere", Allow: []string{"192.0.2.0/24", "198.51.100.7"}},
			server.RedundancyGroup{Name: "local", Allow: []string{"127.0.0.0/8"}},
			server.RedundancyGroup{Name: "rest"}))
		connect(t, addr)
		testutil.Eventually(t, "the session", func() bool { return len(srv.Sessions()) == 1 })
		if g := srv.Sessions()[0].Group(); g != "local" {
			t.Errorf("a loopback client is in group %q, want local", g)
		}
	})
}

// The station of the interop suite, with what a fixture of container contract
// 1.3 of iec104-interop asks of it.
func TestStationExtendedFixture(t *testing.T) {
	fx, err := station.Parse([]byte(`{"station": {"commonAddress": 1},
		"points": [
			{"ioa": 100, "type": "M_SP_NA_1", "value": true, "groups": [1]},
			{"ioa": 104, "type": "M_BO_NA_1", "value": 1431655765, "quality": ["OV", "IV"], "groups": [1, 2]},
			{"ioa": 300, "type": "M_IT_NA_1", "value": 7}],
		"commands": [{"ioa": 500, "type": "C_SC_NA_1", "target": 100}],
		"files": [{"ioa": 30000, "name": 1, "size": 10, "sectionSize": 10}],
		"uploads": [{"ioa": 31000, "name": 1, "maxSize": 20}]}`))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	st := station.Start(t, fx)
	c := connect(t, st.Loopback())
	for group := 1; group <= 2; group++ {
		data, err := c.Interrogate(ctx, 1, asdu.QOIGroup(group))
		if err != nil {
			t.Fatalf("group %d: %v", group, err)
		}
		if got, want := station.Observe(t, data), fx.ExpectedGroup(group); !station.SameObserved(got, want) || len(want) == 0 {
			t.Errorf("group %d: got %v, want %v", group, got, want)
		}
	}
	if _, err := c.Interrogate(ctx, 1, asdu.QOIGroup(3)); !errors.As(err, new(*iec104.NegativeError)) {
		t.Errorf("a group without points: %v", err)
	}

	// Only what the uploads of the fixture take.
	if err := c.PutFile(ctx, 1, 31000, 1, make([]byte, 20)); err != nil {
		t.Errorf("PutFile: %v", err)
	}
	if got, ok := st.Uploaded(31000); !ok || len(got) != 20 {
		t.Errorf("Uploaded: %d octets, %v", len(got), ok)
	}
	for _, r := range []struct {
		ioa  asdu.IOA
		name uint16
		size int
	}{{31000, 2, 10}, {31000, 1, 21}, {30000, 1, 10}, {40000, 1, 10}} {
		if err := c.PutFile(ctx, 1, r.ioa, r.name, make([]byte, r.size)); !errors.As(err, new(*iec104.NegativeError)) {
			t.Errorf("PutFile %+v: %v", r, err)
		}
	}

	// A redundancy group: STOPDT queues the point as it is then, a takeover nothing.
	grp := station.StartGroup(t, fx)
	first := connect(t, grp.Loopback())
	if err := first.Command(ctx, 1, asdu.SingleCommand{IOA: 500, Value: false}); err != nil {
		t.Fatal(err)
	}
	if err := first.StopDT(ctx); err != nil {
		t.Fatal(err)
	}
	testutil.Eventually(t, "the queued event", func() bool { return grp.Server.Pending(station.GroupName) == 1 })
	got := make(chan *asdu.ASDU, 4)
	second := connect(t, grp.Loopback(), client.WithParams(apci.Params{W: 1}),
		client.WithHandler(client.HandlerFunc(func(a *asdu.ASDU) { got <- a })))
	select {
	case a := <-got:
		sp, ok := a.First().(asdu.SinglePoint)
		if !ok || a.Type != asdu.M_SP_NA_1 || a.Cause != asdu.CauseSpontaneous || sp.IOA != 100 || sp.Value {
			t.Errorf("queued event: %s", a)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no queued event")
	}
	testutil.Eventually(t, "the acknowledgement", func() bool { return grp.Server.Pending(station.GroupName) == 0 })
	connect(t, grp.Loopback())
	testutil.Eventually(t, "the takeover", func() bool { return second.State() == iec104.StateDisconnected })
	if p := grp.Server.Pending(station.GroupName); p != 0 {
		t.Errorf("Pending = %d after a takeover, want 0", p)
	}
}

// A full event queue drops its oldest events and says so.
func TestEventQueueOverflow(t *testing.T) {
	l := start(t, []server.Option{server.WithEventQueue(10)})
	srv := l.st.Server
	for i := 1; i <= 25; i++ {
		if err := srv.Enqueue(asdu.New(asdu.CauseSpontaneous, l.ca, asdu.MeasuredScaled{IOA: 201, Value: int16(i)})); err != nil {
			t.Fatal(err)
		}
	}
	if p, d := srv.Pending("default"), srv.Dropped("default"); p != 10 || d != 15 {
		t.Fatalf("Pending %d, Dropped %d; want 10 and 15", p, d)
	}
	rec := &recorder{}
	l.dial(t, client.WithHandler(rec), client.WithParams(apci.Params{W: 1}))
	testutil.Eventually(t, "the ten that were kept", func() bool { return len(rec.all()) == 10 })
	for i, a := range rec.all() {
		if v := a.First().(asdu.MeasuredScaled).Value; int(v) != 16+i {
			t.Fatalf("event %d has value %d, want %d", i, v, 16+i)
		}
	}
	testutil.Eventually(t, "the queue acknowledged", func() bool { return srv.Pending("default") == 0 })
	if err := srv.Enqueue(nil); err == nil {
		t.Error("Enqueue(nil) succeeded")
	}
}

// Broadcast reaches the started sessions only; a session exposes what the
// application needs to know about its controlling station.
func TestBroadcastAndSessions(t *testing.T) {
	l := start(t, nil)
	srv := l.st.Server
	ctx := context.Background()
	recs := []*recorder{{}, {}, {}}
	l.dial(t, client.WithHandler(recs[0]))
	l.dial(t, client.WithHandler(recs[1]))
	l.dial(t, client.WithHandler(recs[2]), client.WithAutoStart(false))
	testutil.Eventually(t, "three sessions, two started", func() bool {
		n := 0
		for _, s := range srv.Sessions() {
			if s.Started() {
				n++
			}
		}
		return len(srv.Sessions()) == 3 && n == 2
	})

	ev := asdu.New(asdu.CauseSpontaneous, l.ca, asdu.DoublePoint{IOA: 101, Value: asdu.DoubleOff, Time: asdu.Now()})
	n, err := srv.Broadcast(ctx, ev)
	if n != 2 || err != nil {
		t.Fatalf("Broadcast = %d, %v; want 2 sessions", n, err)
	}
	testutil.Eventually(t, "the event on both started connections", func() bool {
		return len(recs[0].all()) == 1 && len(recs[1].all()) == 1
	})
	if len(recs[2].all()) != 0 {
		t.Error("the stopped connection received the broadcast")
	}

	ids := map[uint64]bool{}
	for _, s := range srv.Sessions() {
		ids[s.ID()] = true
		remote, ok := s.RemoteAddr().(*net.TCPAddr)
		if !ok || !remote.IP.IsLoopback() || s.LocalAddr() == nil || s.Conn() == nil || s.Err() != nil ||
			s.Context().Err() != nil || s.Group() != "default" {
			t.Errorf("session %d: remote %v local %v err %v group %q", s.ID(), s.RemoteAddr(), s.LocalAddr(), s.Err(), s.Group())
		}
	}
	if len(ids) != 3 {
		t.Errorf("session IDs are not distinct: %v", ids)
	}

	// The station closes one session: its client sees the connection lost.
	var closed *server.Session
	for _, s := range srv.Sessions() {
		if s.Started() {
			closed = s
			break
		}
	}
	_ = closed.Close()
	testutil.Eventually(t, "two sessions left", func() bool { return len(srv.Sessions()) == 2 })
	select {
	case <-closed.Context().Done():
	case <-time.After(2 * time.Second):
		t.Error("the context of a closed session is still alive")
	}
	if err := closed.Send(ctx, ev); err == nil {
		t.Error("Send on a closed session succeeded")
	}
	n, err = srv.Broadcast(ctx, ev)
	if n != 1 || err != nil {
		t.Errorf("Broadcast after the close = %d, %v; want 1", n, err)
	}
}

// Every request method of a redundancy group, and a switchover between two
// living stations.
func TestGroupRequests(t *testing.T) {
	a, b := start(t, nil), start(t, nil)
	ctx := context.Background()
	var switches atomic.Int64
	rec := &recorder{}
	g, err := client.NewGroup([]string{a.st.Loopback(), b.st.Loopback()},
		client.WithParams(testutil.Params()), client.WithRequestTimeout(5*time.Second), client.WithHandler(rec),
		client.WithReconnect(client.Reconnect{MinDelay: 20 * time.Millisecond, MaxDelay: 200 * time.Millisecond}),
		client.WithSwitchHandler(func(*client.Client) { switches.Add(1) }))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = g.Close() }()
	if err := g.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	clients := g.Clients()
	if g.Active() == clients[1] {
		a, b = b, a
		clients[0], clients[1] = clients[1], clients[0]
	}
	testutil.Eventually(t, "the standby", func() bool { return clients[1].State() == iec104.StateStopped })
	ca := a.ca

	exercise := func(what string, l *link) {
		t.Helper()
		data, err := g.Interrogate(ctx, ca, asdu.QOIStation)
		if err != nil || !station.SameObserved(station.Observe(t, data), l.fx.Expected(false)) {
			t.Errorf("%s: Interrogate: %v", what, err)
		}
		if data, err := g.CounterInterrogate(ctx, ca, asdu.CounterGeneral, asdu.FreezeRead); err != nil || len(data) != 1 {
			t.Errorf("%s: CounterInterrogate: %v", what, err)
		}
		if _, err := g.Read(ctx, ca, 100); err != nil {
			t.Errorf("%s: Read: %v", what, err)
		}
		when := time.Date(2026, 1, 2, 3, 4, 5, 6e6, time.UTC)
		if err := g.ClockSync(ctx, ca, when); err != nil || !l.st.ClockTime().Equal(when) {
			t.Errorf("%s: ClockSync: %v, station clock %v", what, err, l.st.ClockTime())
		}
		if err := g.TestCommand(ctx, ca); err != nil {
			t.Errorf("%s: TestCommand: %v", what, err)
		}
		negative(t, g.ResetProcess(ctx, ca, asdu.ResetProcessGeneral), asdu.CauseUnknownType)
		sel := asdu.SingleCommand{IOA: 510, Value: true, Select: true}
		if err := g.Command(ctx, ca, sel); err != nil {
			t.Errorf("%s: select: %v", what, err)
		}
		if err := g.Deactivate(ctx, ca, sel); err != nil {
			t.Errorf("%s: Deactivate: %v", what, err)
		}
		f := l.fx.Files[0]
		if got, err := g.GetFile(ctx, ca, f.IOA, f.Name); err != nil || !bytes.Equal(got, f.Content()) {
			t.Errorf("%s: GetFile: %v", what, err)
		}
		// Deliver a file, find it in the directory, fetch it back.
		up := station.FirstUploadIOA + 5
		note := []byte("delivered over " + what)
		if err := g.PutFile(ctx, ca, up, 2, note[:5], note[5:]); err != nil {
			t.Errorf("%s: PutFile: %v", what, err)
		}
		dir, err := g.ListFiles(ctx, ca, 0)
		if err != nil || len(dir) != len(l.fx.Files)+1 || dir[len(dir)-1].IOA != up || int(dir[len(dir)-1].Length) != len(note) {
			t.Errorf("%s: ListFiles: %d entries, %v", what, len(dir), err)
		}
		if got, err := g.GetFile(ctx, ca, up, 2); err != nil || !bytes.Equal(got, note) {
			t.Errorf("%s: fetching the delivered file: %q, %v", what, got, err)
		}
		if got, ok := l.st.Uploaded(up); !ok || !bytes.Equal(got, note) {
			t.Errorf("%s: the file is not at the station the group is started on", what)
		}
		rec.reset()
		if err := g.Send(ctx, asdu.New(asdu.CauseActivation, ca, asdu.ParameterActivation{IOA: 1})); err != nil {
			t.Errorf("%s: Send: %v", what, err)
		}
		rec.find(t, "the mirror of the raw send", func(a *asdu.ASDU) bool { return a.Type == asdu.P_AC_NA_1 && a.Negative })
	}
	exercise("first path", a)

	// A set point on the first station tells the two apart afterwards.
	if err := g.Command(ctx, ca, asdu.SetpointScaled{IOA: 504, Value: 99}); err != nil {
		t.Fatal(err)
	}
	before := switches.Load()
	if err := g.Switchover(ctx); err != nil {
		t.Fatalf("Switchover: %v", err)
	}
	if g.Active() != clients[1] || switches.Load() != before+1 {
		t.Fatalf("after Switchover: active is the old path %v, %d switch callbacks", g.Active() == clients[0], switches.Load()-before)
	}
	if clients[0].State() != iec104.StateStopped || clients[1].State() != iec104.StateStarted {
		t.Errorf("after Switchover: old path %s, new path %s", clients[0].State(), clients[1].State())
	}
	r, err := g.Read(ctx, ca, 201)
	if err != nil {
		t.Fatal(err)
	}
	if v := station.Observe(t, []*asdu.ASDU{r})[0].Value; v != 1234.0 {
		t.Errorf("after Switchover the group reads %v: still the first station", v)
	}
	exercise("second path", b)

	// And back.
	if err := g.Switchover(ctx); err != nil || g.Active() != clients[0] {
		t.Fatalf("second Switchover: %v", err)
	}
	if r, err := g.Read(ctx, ca, 201); err != nil || station.Observe(t, []*asdu.ASDU{r})[0].Value != 99.0 {
		t.Errorf("back on the first station: %v", err)
	}
}

// What a caller sees when a request cannot complete, and that the
// connection is none the worse for it.
func TestRequestFailures(t *testing.T) {
	release := make(chan struct{})
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	var readsSeen atomic.Int64
	// heard tells that the station has a command to an object it never
	// answers for, which is then pending.
	heard := map[asdu.IOA]chan struct{}{4: make(chan struct{}, 1), 5: make(chan struct{}, 1)}
	srv, addr := serve(t, server.HandlerFunc(func(s *server.Session, req *asdu.ASDU) {
		switch o := req.First().(type) {
		case asdu.SingleCommand:
			if ch, ok := heard[o.IOA]; ok {
				select {
				case ch <- struct{}{}:
				default:
				}
				return // never answered
			}
			if o.IOA == 1 || o.IOA == 6 {
				return // never answered
			}
			_ = s.Confirm(req)
		case asdu.Read:
			readsSeen.Add(1)
			go func() { // answered late, from outside the handler
				<-release
				_ = s.Send(s.Context(), asdu.New(asdu.CauseRequest, req.CommonAddr, asdu.SinglePoint{IOA: o.IOA, Value: true}))
			}()
		}
	}))
	c := connect(t, addr, client.WithRequestTimeout(200*time.Millisecond))
	ctx := context.Background()

	// The request timeout.
	if err := c.Command(ctx, 1, asdu.SingleCommand{IOA: 1}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("unanswered command: %v", err)
	}
	// The command waits for its answer, which must not be taken for an
	// identical command's: until it arrives or the wait ends such a
	// command is refused.
	if err := c.Command(ctx, 1, asdu.SingleCommand{IOA: 1}); !errors.Is(err, iec104.ErrBusy) || !errors.Is(err, iec104.ErrPending) {
		t.Errorf("command while an identical one waits for its answer: %v, want ErrBusy and ErrPending", err)
	}
	// The caller's deadline and the caller's cancellation.
	dctx, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
	err := c.Command(dctx, 1, asdu.SingleCommand{IOA: 6})
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("command with a deadline: %v", err)
	}
	cctx, cancel := context.WithCancel(ctx)
	go func() {
		select {
		case <-heard[4]: // the command is pending at the station
		case <-cctx.Done():
		}
		cancel()
	}()
	err = c.Command(cctx, 1, asdu.SingleCommand{IOA: 4})
	cancel()
	if !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled command: %v", err)
	}
	// Two requests whose answers could not be told apart.
	long, cancelLong := context.WithTimeout(ctx, 5*time.Second)
	defer cancelLong()
	first := make(chan error, 1)
	go func() {
		_, err := c.Read(long, 1, 50)
		first <- err
	}()
	testutil.Eventually(t, "the first read at the station", func() bool { return readsSeen.Load() == 1 })
	if _, err := c.Read(ctx, 1, 50); !errors.Is(err, iec104.ErrBusy) {
		t.Errorf("a second read of the same object: %v, want ErrBusy", err)
	}
	// Requests for other objects are not held up by the pending one.
	if err := c.Command(ctx, 1, asdu.SingleCommand{IOA: 2}); err != nil {
		t.Errorf("command while a read is pending: %v", err)
	}
	once.Do(func() { close(release) })
	if err := <-first; err != nil {
		t.Errorf("the pending read: %v", err)
	}
	// An ASDU that cannot be encoded never reaches the wire.
	if err := c.Command(ctx, 1, asdu.DoubleCommand{IOA: 3, Value: 9}); !errors.Is(err, asdu.ErrInvalidValue) {
		t.Errorf("command with an impossible value: %v", err)
	}
	if err := c.Command(ctx, 1, asdu.SinglePoint{IOA: 3}); !errors.Is(err, asdu.ErrTypeMismatch) {
		t.Errorf("Command with a monitoring object: %v", err)
	}
	if err := c.Command(ctx, 1, nil); err == nil {
		t.Error("Command(nil) succeeded")
	}
	if err := c.Command(ctx, 1, asdu.SingleCommand{IOA: 2}); err != nil {
		t.Errorf("command after all the failures: %v", err)
	}

	// The station shuts down under a pending request.
	pending := make(chan error, 1)
	go func() {
		pending <- c.Command(long, 1, asdu.SingleCommand{IOA: 5})
	}()
	select {
	case <-heard[5]:
	case <-time.After(30 * time.Second):
		t.Fatal("the command did not reach the station")
	}
	_ = srv.Close()
	select {
	case err := <-pending:
		if !errors.Is(err, iec104.ErrConnectionLost) {
			t.Errorf("request pending at shutdown: %v, want ErrConnectionLost", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the pending request outlived the station")
	}
	testutil.Eventually(t, "the client disconnected", func() bool { return c.State() == iec104.StateDisconnected })
	if err := c.Command(ctx, 1, asdu.SingleCommand{IOA: 2}); !errors.Is(err, iec104.ErrNotConnected) {
		t.Errorf("command without a connection: %v", err)
	}
}

// A handler that panics costs its session, not the station.
func TestHandlerPanic(t *testing.T) {
	srv, addr := serve(t, server.HandlerFunc(func(s *server.Session, req *asdu.ASDU) {
		if req.First().Address() == 13 {
			panic("unlucky")
		}
		_ = s.Confirm(req)
	}))
	ctx := context.Background()
	victim, bystander := connect(t, addr, client.WithRequestTimeout(2*time.Second)), connect(t, addr)
	if err := victim.Command(ctx, 1, asdu.SingleCommand{IOA: 13}); !errors.Is(err, iec104.ErrConnectionLost) {
		t.Errorf("command whose handler panics: %v, want ErrConnectionLost", err)
	}
	testutil.Eventually(t, "one session left", func() bool { return len(srv.Sessions()) == 1 })
	if err := bystander.Command(ctx, 1, asdu.SingleCommand{IOA: 1}); err != nil {
		t.Errorf("another session after the panic: %v", err)
	}
	if err := connect(t, addr).Command(ctx, 1, asdu.SingleCommand{IOA: 1}); err != nil {
		t.Errorf("a new session after the panic: %v", err)
	}
}

// TLS with client certificates, through ListenAndServe.
func TestMutualTLS(t *testing.T) {
	srvTLS, cliTLS := testutil.TLSConfigs(t)
	srvTLS.ClientAuth = tls.RequireAndVerifyClientCert
	srvTLS.ClientCAs = cliTLS.RootCAs
	srv, err := server.New(&echo{}, server.WithTLS(srvTLS), server.WithParams(testutil.Params()))
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.ListenAndServe("127.0.0.1:0") }()
	t.Cleanup(func() { _ = srv.Close() })
	testutil.Eventually(t, "the listener", func() bool { return srv.Addr() != nil })
	addr := srv.Addr().String()
	ctx := context.Background()

	withCert := cliTLS.Clone()
	withCert.Certificates = srvTLS.Certificates
	rec := &recorder{}
	c := connect(t, addr, client.WithTLS(withCert), client.WithHandler(rec))
	if err := c.Send(ctx, asdu.New(asdu.CauseSpontaneous, 1, asdu.SinglePoint{IOA: 1, Value: true})); err != nil {
		t.Fatal(err)
	}
	rec.find(t, "the echo over mutual TLS", func(a *asdu.ASDU) bool { return a.Type == asdu.M_SP_NA_1 })
	testutil.Eventually(t, "the session", func() bool { return len(srv.Sessions()) == 1 })
	if tc, ok := srv.Sessions()[0].Conn().(*tls.Conn); !ok || len(tc.ConnectionState().PeerCertificates) != 1 {
		t.Error("the session does not expose the client certificate")
	}

	short, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	for name, cfg := range map[string]*tls.Config{"no certificate": cliTLS, "plain TCP": nil} {
		opts := []client.Option{client.WithParams(testutil.Params())}
		if cfg != nil {
			opts = append(opts, client.WithTLS(cfg))
		}
		if bad, err := client.Dial(short, addr, opts...); err == nil {
			_ = bad.Close()
			t.Errorf("%s: connected and started", name)
		}
	}
	_, untrusted := testutil.TLSConfigs(t)
	if bad, err := client.Dial(short, addr, client.WithTLS(untrusted)); err == nil {
		_ = bad.Close()
		t.Error("a client that does not trust the station connected")
	}
	if n := len(srv.Sessions()); n != 1 {
		t.Errorf("%d sessions after the refused attempts", n)
	}
}

// What a station sends on its own: end of initialization when data transfer
// starts, then spontaneous and cyclic data, interleaved with a request.
func TestUnsolicited(t *testing.T) {
	const events = 200
	_, addr := serve(t, server.HandlerFunc(func(s *server.Session, req *asdu.ASDU) {
		_ = s.Confirm(req)
		_ = s.Send(s.Context(), asdu.New(asdu.CauseInterrogatedStation, req.CommonAddr, asdu.SinglePoint{IOA: 1, Value: true}))
		_ = s.Terminate(req)
	}), server.WithStateHandler(func(s *server.Session, state iec104.State, _ error) {
		if state != iec104.StateStarted {
			return
		}
		_ = s.Send(s.Context(), asdu.New(asdu.CauseInitialized, 1, asdu.EndOfInitialization{Cause: asdu.InitLocalPowerOn}))
		go func() {
			for i := range events {
				cause := asdu.CauseSpontaneous
				if i%2 == 1 {
					cause = asdu.CausePeriodic
				}
				if s.Send(s.Context(), asdu.New(cause, 1, asdu.MeasuredScaled{IOA: 5, Value: int16(i)})) != nil {
					return
				}
			}
		}()
	}))
	rec := &recorder{}
	c := connect(t, addr, client.WithHandler(rec))
	ctx := context.Background()
	for i := range 20 {
		data, err := c.Interrogate(ctx, 1, asdu.QOIStation)
		if err != nil || len(data) != 1 {
			t.Fatalf("Interrogate %d amid unsolicited data: %d ASDUs, %v", i, len(data), err)
		}
	}
	testutil.Eventually(t, "every event", func() bool {
		n := 0
		for _, a := range rec.all() {
			if a.Type == asdu.M_ME_NB_1 {
				n++
			}
		}
		return n == events
	})
	all := rec.all()
	if all[0].Type != asdu.M_EI_NA_1 || all[0].Cause != asdu.CauseInitialized {
		t.Errorf("first ASDU is %s, want the end of initialization", all[0])
	}
	next := 0
	for _, a := range all {
		if v, ok := a.First().(asdu.MeasuredScaled); ok {
			if int(v.Value) != next {
				t.Fatalf("event %d arrived as %d", next, v.Value)
			}
			next++
		}
	}
}

// STOPDT and STARTDT in the middle of a stream of queued events: nothing is
// lost, nothing arrives out of order.
func TestStopDuringEventStream(t *testing.T) {
	tight := apci.DefaultParams()
	tight.K, tight.W = 1, 1
	for name, p := range map[string]apci.Params{"default windows": apci.DefaultParams(), "k=w=1": tight} {
		t.Run(name, func(t *testing.T) { stopDuringEventStream(t, p) })
	}
}

// streamWire records, through the client's Metrics and so in the order of
// the wire, the events (I frames of M_BO_NA_1) the client receives, how
// many had arrived when each STOPDT con did, and how many arrived while
// data transfer was stopped: after a STOPDT con, before the next STARTDT
// con. The Metrics run behind the link: seen tells of each STOPDT con and
// STARTDT con recorded.
type streamWire struct {
	iec104.NopMetrics
	mu      sync.Mutex
	events  int
	stopped bool
	atStop  []int
	late    []int // per round
	starts  int
	seen    chan struct{}
}

func (w *streamWire) OnFrameReceived(_ net.Addr, f apci.Frame, _ int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	switch {
	case f.Format == apci.FormatI && len(f.ASDU) > 0 && asdu.TypeID(f.ASDU[0]) == asdu.M_BO_NA_1:
		w.events++
		if w.stopped {
			w.late[len(w.late)-1]++
		}
	case f.Format == apci.FormatU && f.Function == apci.StopDTCon:
		w.stopped = true
		w.atStop = append(w.atStop, w.events)
		w.late = append(w.late, 0)
		w.seen <- struct{}{}
	case f.Format == apci.FormatU && f.Function == apci.StartDTCon:
		w.stopped = false
		w.starts++
		if w.starts > 1 {
			w.seen <- struct{}{}
		}
	}
}

// recorded waits until the Metrics have recorded the confirmation of the
// STOPDT or STARTDT that returned.
func (w *streamWire) recorded(t *testing.T, what string) {
	t.Helper()
	select {
	case <-w.seen:
	case <-time.After(30 * time.Second):
		t.Fatalf("timed out waiting for the Metrics to record %s", what)
	}
}

// round returns how many events had arrived at the STOPDT con of round r,
// and how many arrived after it while data transfer was stopped.
func (w *streamWire) round(r int) (atStop, late int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.atStop[r], w.late[r]
}

func stopDuringEventStream(t *testing.T, p apci.Params) {
	const events = 3000
	// The queue holds the whole stream: nothing may be dropped.
	l := start(t, []server.Option{server.WithEventQueue(events), server.WithParams(p)}, client.WithParams(p))
	srv := l.st.Server
	var mu sync.Mutex
	var got []int
	changed := make(chan struct{}, 1)
	wire := &streamWire{seen: make(chan struct{}, 1)}
	c := l.dial(t, client.WithMetrics(wire), client.WithHandler(client.HandlerFunc(func(a *asdu.ASDU) {
		if v, ok := a.First().(asdu.Bitstring32); ok {
			mu.Lock()
			got = append(got, int(v.Value))
			mu.Unlock()
			select {
			case changed <- struct{}{}:
			default:
			}
		}
	})))
	// waitFor waits until cond holds for what the Handler was given.
	waitFor := func(what string, cond func(got []int) bool) {
		t.Helper()
		deadline := time.NewTimer(30 * time.Second)
		defer deadline.Stop()
		for {
			mu.Lock()
			ok := cond(got)
			mu.Unlock()
			if ok {
				return
			}
			select {
			case <-changed:
			case <-deadline.C:
				t.Fatalf("timed out waiting for %s", what)
			}
		}
	}
	all := func(got []int) bool { return len(got) > 0 && got[len(got)-1] == events-1 }
	ctx := context.Background()
	feeding := make(chan struct{})
	go func() {
		defer close(feeding)
		for i := range events {
			if err := srv.Enqueue(asdu.New(asdu.CauseSpontaneous, l.ca, asdu.Bitstring32{IOA: 103, Value: uint32(i)})); err != nil {
				t.Errorf("Enqueue %d: %v", i, err)
				return
			}
			if i%100 == 0 {
				time.Sleep(time.Millisecond) // pacing: the rounds fall inside the stream
			}
		}
	}()
	handled := 0
	for round := range 8 {
		// An event of this started period first, unless the stream is over.
		waitFor("an event after STARTDT", func(got []int) bool { return len(got) > handled || all(got) })
		if err := c.StopDT(ctx); err != nil {
			t.Fatalf("StopDT %d: %v", round, err)
		}
		wire.recorded(t, "STOPDT con")
		// The Handler runs on the dispatcher, which may still deliver what
		// arrived before the confirmation: it is given exactly that, and
		// nothing arrives on the wire until STARTDT is confirmed.
		atStop, _ := wire.round(round)
		waitFor(fmt.Sprintf("the %d events received before STOPDT con %d", atStop, round),
			func(got []int) bool { return len(got) >= atStop })
		mu.Lock()
		handled = len(got)
		mu.Unlock()
		if handled != atStop {
			t.Errorf("round %d: the Handler was given %d events, %d arrived before STOPDT con", round, handled, atStop)
		}
		if err := c.StartDT(ctx); err != nil {
			t.Fatalf("StartDT %d: %v", round, err)
		}
		wire.recorded(t, "STARTDT con")
		if _, late := wire.round(round); late != 0 {
			t.Errorf("round %d: %d events arrived while data transfer was stopped", round, late)
		}
	}
	<-feeding
	waitFor("every event", all)
	mu.Lock()
	defer mu.Unlock()
	seen := make([]int, events)
	last := -1
	for _, v := range got {
		seen[v]++
		if v < last {
			t.Fatalf("event %d after event %d", v, last)
		}
		last = v
	}
	missing, repeated := 0, 0
	for _, n := range seen {
		switch {
		case n == 0:
			missing++
		case n > 1:
			repeated++
		}
	}
	if missing != 0 || repeated != 0 {
		t.Errorf("%d events missing, %d delivered more than once", missing, repeated)
	}
	if d := srv.Dropped("default"); d != 0 {
		t.Errorf("%d events dropped", d)
	}
	if d := c.DroppedObservations(); d != 0 {
		t.Errorf("%d Metrics calls dropped: the record of the wire is incomplete", d)
	}
	if d := c.DroppedSecurityLogEntries(); d != 0 {
		t.Errorf("%d security entries dropped", d)
	}
}

// Many requests at once on one connection: every answer goes to the request
// it belongs to.
func TestConcurrentRequestsOnOneConnection(t *testing.T) {
	_, addr := serve(t, server.HandlerFunc(func(s *server.Session, req *asdu.ASDU) {
		ioa := req.First().Address()
		switch req.Type {
		case asdu.C_RD_NA_1:
			_ = s.Send(s.Context(), asdu.New(asdu.CauseRequest, req.CommonAddr, asdu.Bitstring32{IOA: ioa, Value: uint32(ioa) * 3}))
		default:
			// Odd objects refuse; even ones execute and terminate.
			if ioa%2 == 1 {
				_ = s.Negative(req)
				return
			}
			_ = s.Confirm(req)
			_ = s.Terminate(req)
		}
	}))
	c := connect(t, addr)
	ctx := context.Background()
	const workers, rounds = 32, 100
	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			ioa := asdu.IOA(1000 + w)
			for i := range rounds {
				a, err := c.Read(ctx, 1, ioa)
				if err != nil {
					t.Errorf("worker %d: Read: %v", w, err)
					return
				}
				if v := a.First().(asdu.Bitstring32); v.IOA != ioa || v.Value != uint32(ioa)*3 {
					t.Errorf("worker %d read %+v", w, v)
					return
				}
				err = c.Command(ctx, 1, asdu.SetpointScaled{IOA: ioa, Value: int16(i)})
				var neg *iec104.NegativeError
				if refused := errors.As(err, &neg); refused != (ioa%2 == 1) || (err != nil && !refused) {
					t.Errorf("worker %d: command to object %d: %v", w, ioa, err)
					return
				}
			}
		})
	}
	wg.Wait()
}

// One server, several stations: requests are routed by common address.
func TestSeveralStations(t *testing.T) {
	mux := server.NewMux()
	mux.HandleFunc(asdu.C_RD_NA_1, func(s *server.Session, req *asdu.ASDU) {
		_ = s.Send(s.Context(), asdu.New(asdu.CauseRequest, req.CommonAddr,
			asdu.MeasuredScaled{IOA: req.First().Address(), Value: int16(req.CommonAddr) * 100}))
	})
	mux.HandleFunc(asdu.C_IC_NA_1, func(s *server.Session, req *asdu.ASDU) {
		// A broadcast interrogation is answered by every station in turn.
		stations := []asdu.CommonAddr{req.CommonAddr}
		if req.CommonAddr == asdu.Broadcast {
			stations = []asdu.CommonAddr{1, 2, 3}
		}
		for _, ca := range stations {
			_ = s.Send(s.Context(), asdu.New(asdu.CauseInterrogatedStation, ca, asdu.SinglePoint{IOA: asdu.IOA(ca), Value: true}))
		}
		last := *req
		last.CommonAddr = stations[len(stations)-1]
		_ = s.Confirm(&last)
		_ = s.Terminate(&last)
	})
	_, addr := serve(t, mux, server.WithCommonAddrs(1, 2, 3))
	c := connect(t, addr)
	ctx := context.Background()
	for _, ca := range []asdu.CommonAddr{1, 2, 3} {
		a, err := c.Read(ctx, ca, 9)
		if err != nil {
			t.Fatalf("Read from station %d: %v", ca, err)
		}
		if v := a.First().(asdu.MeasuredScaled); a.CommonAddr != ca || v.Value != int16(ca)*100 {
			t.Errorf("station %d answered %s %+v", ca, a, v)
		}
	}
	_, err := c.Read(ctx, 4, 9)
	negative(t, err, asdu.CauseUnknownCommonAddr)
	data, err := c.Interrogate(ctx, asdu.Broadcast, asdu.QOIStation)
	if err != nil || len(data) != 3 {
		t.Errorf("broadcast interrogation: %d ASDUs, %v; want one of each station", len(data), err)
	}
}

// blackhole is a dialer whose connections can go silent: nothing is
// delivered in either direction any more, and neither side is told. It is
// what a failed link looks like to TCP for the first minutes.
type blackhole struct {
	silent atomic.Bool
	dials  atomic.Int64
}

type blackholeConn struct {
	net.Conn
	hole *blackhole
	dead atomic.Bool
}

func (b *blackhole) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	b.dials.Add(1)
	var d net.Dialer
	conn, err := d.DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	return &blackholeConn{Conn: conn, hole: b}, nil
}

func (c *blackholeConn) Write(p []byte) (int, error) {
	if c.hole.silent.Load() {
		c.dead.Store(true)
	}
	if c.dead.Load() {
		return len(p), nil // sent, as far as the sender can tell
	}
	return c.Conn.Write(p)
}

// Close on a dead link does not reach the other side either: no FIN gets
// through. The station must find out by its own timers, so the connection
// is only really closed well after they have expired.
func (c *blackholeConn) Close() error {
	if c.hole.silent.Load() {
		c.dead.Store(true)
	}
	if !c.dead.Load() {
		return c.Conn.Close()
	}
	// Ends a Read in progress, locally.
	_ = c.SetReadDeadline(time.Now())
	time.AfterFunc(3*time.Second, func() { _ = c.Conn.Close() })
	return nil
}

func (c *blackholeConn) Read(p []byte) (int, error) {
	for {
		n, err := c.Conn.Read(p)
		if err != nil || (!c.dead.Load() && !c.hole.silent.Load()) {
			return n, err
		}
		c.dead.Store(true) // what arrives on a dead link is lost
	}
}

// The link goes silent without closing: both sides find out through their
// timers (t3 and t1), report a timeout and, once the link is back, the
// client reconnects.
func TestSilentLink(t *testing.T) {
	p := apci.Params{T1: 400 * time.Millisecond, T2: 100 * time.Millisecond, T3: 200 * time.Millisecond}
	var srvEnd, cliErr errBox
	var cliStates states
	hole := &blackhole{}
	l := start(t, []server.Option{server.WithParams(p),
		server.WithStateHandler(func(_ *server.Session, s iec104.State, err error) {
			if s == iec104.StateDisconnected && err != nil {
				srvEnd.add(err)
			}
		})},
		client.WithParams(p), client.WithDialer(hole),
		client.WithStateHandler(func(s iec104.State, err error) {
			if err != nil {
				cliErr.add(err)
			}
			cliStates.add(s, err)
		}),
		client.WithReconnect(client.Reconnect{MinDelay: 50 * time.Millisecond, MaxDelay: 100 * time.Millisecond}))
	ctx := context.Background()
	c := l.dial(t)
	if c.Addr() != l.st.Loopback() {
		t.Errorf("Addr = %s", c.Addr())
	}
	if _, err := c.Interrogate(ctx, l.ca, asdu.QOIStation); err != nil {
		t.Fatal(err)
	}

	hole.silent.Store(true)
	// A request into the silence fails when the client gives up on the link.
	begin := time.Now()
	_, err := c.Read(ctx, l.ca, 100)
	if !errors.Is(err, iec104.ErrTimeout) && !errors.Is(err, iec104.ErrConnectionLost) {
		t.Errorf("request on a silent link: %v, want ErrTimeout", err)
	}
	if d := time.Since(begin); d > 3*time.Second {
		t.Errorf("the client took %s to give up with t1 = 400ms", d)
	}
	testutil.Eventually(t, "the client reported the timeout", func() bool { return cliErr.has(iec104.ErrTimeout) })
	testutil.Eventually(t, "the station reported the timeout", func() bool { return srvEnd.has(iec104.ErrTimeout) })

	// While the link is down every new connection dies the same way: the
	// first "connecting!" is the loss of the connection, the next one a
	// connection made in the silence that died.
	cliStates.waitFor(t, "a connection made in the silence to die", func(s string) bool {
		return strings.Count(s, "connecting!") >= 2
	})
	hole.silent.Store(false)
	testutil.Eventually(t, "the client is back", func() bool {
		if c.State() != iec104.StateStarted {
			return false
		}
		rctx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		_, err := c.Read(rctx, l.ca, 100)
		return err == nil
	})
	// The sessions of the dead connections are gone: each ended by the
	// station's own timers, as no close gets through a silent link.
	testutil.Eventually(t, "the station kept the one session that is alive", func() bool {
		return len(l.st.Server.Sessions()) == 1
	})
	if hole.dials.Load() < 2 {
		t.Errorf("%d dials: the client did not reconnect", hole.dials.Load())
	}
	// A client that reconnects goes straight to "connecting", with the reason.
	if got := cliStates.String(); !strings.Contains(got, "started connecting!") || !strings.HasSuffix(got, "started") {
		t.Errorf("client states: %s", got)
	}
}

// New and Connect, as the two steps Dial combines.
func TestConnectInTwoSteps(t *testing.T) {
	l := start(t, nil)
	ctx := context.Background()
	c, err := client.New(l.st.Loopback(), client.WithAutoStart(false))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if c.State() != iec104.StateDisconnected {
		t.Errorf("state before Connect: %s", c.State())
	}
	if err := c.StartDT(ctx); !errors.Is(err, iec104.ErrNotConnected) {
		t.Errorf("StartDT before Connect: %v", err)
	}
	if err := c.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.Connect(ctx); err == nil {
		t.Error("a second Connect on an established connection succeeded")
	}
	if err := c.StartDT(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.StartDT(ctx); err != nil {
		t.Errorf("a second StartDT: %v", err)
	}
	if _, err := c.Interrogate(ctx, l.ca, asdu.QOIStation); err != nil {
		t.Error(err)
	}
	// Closed for good: Close is idempotent and nothing works afterwards.
	if err := c.Close(); err != nil {
		t.Error(err)
	}
	if err := c.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
	if err := c.Connect(ctx); !errors.Is(err, iec104.ErrClosed) {
		t.Errorf("Connect after Close: %v", err)
	}
	if _, err := c.Interrogate(ctx, l.ca, asdu.QOIStation); !errors.Is(err, iec104.ErrClosed) {
		t.Errorf("Interrogate after Close: %v", err)
	}

	// Options that cannot work are refused before anything is dialled.
	if _, err := client.New(l.st.Loopback(), client.WithParams(apci.Params{K: 4, W: 0x8000})); !errors.Is(err, apci.ErrInvalidParams) {
		t.Errorf("w > 32767: %v", err)
	}
	if _, err := server.New(nil, server.WithParams(apci.Params{T1: time.Second, T2: 2 * time.Second})); !errors.Is(err, apci.ErrInvalidParams) {
		t.Errorf("t2 > t1: %v", err)
	}
	// Nothing listens.
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	dead := ln.Addr().String()
	_ = ln.Close()
	if _, err := client.Dial(ctx, dead); !errors.Is(err, iec104.ErrConnectFailed) {
		t.Errorf("Dial to a closed port: %v", err)
	}
}

// Several controlling stations, each issuing every kind of request at once
// on its connection, against one station: every request returns what it
// returns alone. A request that takes an ASDU meant for another one, on
// either side, shows up as a wrong result or a protocol violation.
func TestEveryRequestAtOnce(t *testing.T) {
	transports(t, func(t *testing.T, l *link) {
		ctx := context.Background()
		const rounds = 12
		const clients = 4
		points := len(l.fx.Expected(false))
		counters := len(l.fx.Expected(true))
		small, large := l.fx.Files[0], l.fx.Files[len(l.fx.Files)-1]

		var wg sync.WaitGroup
		for i := range clients {
			c := l.dial(t, client.WithRequestTimeout(20*time.Second))
			upload := station.FirstUploadIOA + 500 + asdu.IOA(i)
			data := bytes.Repeat([]byte{byte(i + 1), 0x33}, 1500+i)
			kinds := map[string]func() error{
				"Interrogate": func() error {
					got, err := c.Interrogate(ctx, l.ca, asdu.QOIStation)
					if err == nil && len(station.Observe(t, got)) != points {
						err = fmt.Errorf("%d values, want %d", len(station.Observe(t, got)), points)
					}
					return err
				},
				"CounterInterrogate": func() error {
					got, err := c.CounterInterrogate(ctx, l.ca, asdu.CounterGeneral, asdu.FreezeRead)
					if err == nil && len(station.Observe(t, got)) != counters {
						err = fmt.Errorf("%d counters, want %d", len(station.Observe(t, got)), counters)
					}
					return err
				},
				"Read": func() error {
					a, err := c.Read(ctx, l.ca, 103)
					if err == nil && (a.Type != asdu.M_BO_NA_1 || a.First().Address() != 103) {
						err = fmt.Errorf("got %s", a)
					}
					return err
				},
				"Read counter": func() error {
					a, err := c.Read(ctx, l.ca, 300)
					if err == nil && a.Type != asdu.M_IT_NA_1 {
						err = fmt.Errorf("got %s", a)
					}
					return err
				},
				"Command":     func() error { return c.Command(ctx, l.ca, asdu.SetpointScaled{IOA: 504, Value: 77}) },
				"TestCommand": func() error { return c.TestCommand(ctx, l.ca) },
				"GetFile": func() error {
					got, err := c.GetFile(ctx, l.ca, large.IOA, large.Name)
					if err == nil && !bytes.Equal(got, large.Content()) {
						err = fmt.Errorf("%d octets that are not the file", len(got))
					}
					return err
				},
				"GetFile small": func() error {
					got, err := c.GetFile(ctx, l.ca, small.IOA, small.Name)
					if err == nil && !bytes.Equal(got, small.Content()) {
						err = fmt.Errorf("%d octets that are not the file", len(got))
					}
					return err
				},
				"PutFile": func() error {
					if err := c.PutFile(ctx, l.ca, upload, 1, data[:1000], data[1000:]); err != nil {
						return err
					}
					if got, ok := l.st.Uploaded(upload); !ok || !bytes.Equal(got, data) {
						return fmt.Errorf("the station holds %d octets that are not what was delivered", len(got))
					}
					return nil
				},
				"ListFiles": func() error {
					dir, err := c.ListFiles(ctx, l.ca, 0)
					if err != nil {
						return err
					}
					if len(dir) < len(l.fx.Files) || dir[0].IOA != small.IOA {
						return fmt.Errorf("directory of %d entries, first %d", len(dir), dir[0].IOA)
					}
					return nil
				},
			}
			for name, run := range kinds {
				wg.Go(func() {
					for round := range rounds {
						if err := run(); err != nil {
							t.Errorf("client %d, %s, round %d: %v", i, name, round, err)
							return
						}
					}
				})
			}
		}
		wg.Wait()
	})
}
