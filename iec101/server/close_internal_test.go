// SPDX-License-Identifier: MIT

package server

import (
	"bytes"
	"errors"
	"log"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	iec60870 "github.com/otfabric/go-iec60870-5"
	"github.com/otfabric/go-iec60870-5/asdu"
	"github.com/otfabric/go-iec60870-5/iec101"
	"github.com/otfabric/go-iec60870-5/internal/lane"
	"github.com/otfabric/go-iec60870-5/internal/testutil/leakcheck"
)

// syncBuffer is a log destination for several goroutines.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (w *syncBuffer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

func (w *syncBuffer) String() string {
	lane.Settle() // the Logger and Metrics run on lanes
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.String()
}

// C11: Close while the Handler is held, with the link layer's user data
// queued behind it (a command and an ASDU that does not decode) and
// monitor-direction ASDUs queued for the controlling station. Once the
// Handler is released, Close reports the command as OutcomeDropped, the
// undecodable ASDU as OutcomeUndecodable, and both numbers in one Warn
// entry; user data the link layer hands over after Close is not accepted.
func TestCloseReportsWhatIsQueued(t *testing.T) {
	for _, mode := range []iec101.Mode{iec101.ModeUnbalanced, iec101.ModeBalanced} {
		t.Run(mode.String(), func(t *testing.T) {
			check := leakcheck.Check(t)
			p := iec101.DefaultParams()
			p.Mode = mode
			inHandler, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			var mu sync.Mutex
			outcomes := map[Outcome]int{}
			var logs syncBuffer
			a, b := net.Pipe() // nobody reads a: what the station sends stays queued
			s, err := New(b, Config{Params: p, LinkAddr: 3, Remote: 1,
				Logger: iec60870.NewStdLogger(log.New(&logs, "", 0)),
				Handler: HandlerFunc(func(*Server, *asdu.ASDU) {
					once.Do(func() { close(inHandler); <-release })
				}),
				OnRequest: func(ev RequestEvent) {
					mu.Lock()
					outcomes[ev.Outcome]++
					mu.Unlock()
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			command := func(ioa asdu.IOA) []byte {
				raw, err := asdu.New(asdu.CauseActivation, 5, asdu.SingleCommand{IOA: ioa, Value: true}).Encode(s.cfg.ASDU)
				if err != nil {
					t.Fatal(err)
				}
				return raw
			}
			if !s.receive(command(1)) {
				t.Fatal("first command not accepted")
			}
			select {
			case <-inHandler:
			case <-time.After(5 * time.Second):
				t.Fatal("the Handler was not called")
			}
			if !s.receive(command(2)) || !s.receive([]byte{0xff}) {
				t.Fatal("user data behind the Handler not accepted")
			}
			for i := range 3 {
				if err := s.Send(asdu.New(asdu.CauseSpontaneous, 5, asdu.SinglePoint{IOA: asdu.IOA(10 + i)})); err != nil {
					t.Fatalf("Send %d: %v", i, err)
				}
			}
			closed := make(chan error, 1)
			go func() { closed <- s.Close() }()
			<-s.Done()
			close(release)
			if err := <-closed; err != nil {
				t.Fatal(err)
			}
			if s.receive(command(3)) {
				t.Error("user data accepted after Close")
			}
			mu.Lock()
			if outcomes[OutcomeDropped] != 1 || outcomes[OutcomeUndecodable] != 1 {
				t.Errorf("outcomes %v, want one dropped and one undecodable", outcomes)
			}
			mu.Unlock()
			<-s.log.Flush()
			lane.Settle()
			out := logs.String()
			if !strings.Contains(out, "ASDUs dropped at close") || !strings.Contains(out, "received=1") {
				t.Errorf("Warn entry missing or without the queued ASDUs:\n%s", out)
			}
			if n := s.NoReplyDropped(); n != 0 {
				t.Errorf("NoReplyDropped %d, want 0", n)
			}
			if err := s.Send(asdu.New(asdu.CauseSpontaneous, 5, asdu.SinglePoint{IOA: 1})); !errors.Is(err, iec101.ErrClosed) {
				t.Errorf("Send after Close: %v", err)
			}
			_ = a.Close()
			check()
		})
	}
}
