// SPDX-License-Identifier: MIT

package e2e

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"
	"github.com/otfabric/go-iec60870-5/ft12"
	"github.com/otfabric/go-iec60870-5/iec101"
	"github.com/otfabric/go-iec60870-5/iec101/client"
	"github.com/otfabric/go-iec60870-5/iec101/server"
	"github.com/otfabric/go-iec60870-5/internal/testutil/serialline"
	"github.com/otfabric/go-iec60870-5/link"
	"github.com/otfabric/go-iec60870-5/telecontrol"
)

// refusalFirst is the station's end of a line on which a refusal (NACK)
// reaches the client right after the frame of a command went out, ahead
// of the station's own acknowledgement of that frame: a late answer to an
// earlier message, which FT1.2 does not tell apart from an answer to the
// command since its responses carry no frame count bit.
type refusalFirst struct {
	io.ReadWriteCloser
	nack  []byte
	armed atomic.Bool
	sent  atomic.Int32
}

func (l *refusalFirst) Read(b []byte) (int, error) {
	n, err := l.ReadWriteCloser.Read(b)
	if n > 0 && l.armed.Load() && bytes.Contains(b[:n], []byte{byte(asdu.C_SC_NA_1), 0x01, byte(asdu.CauseActivation)}) {
		l.armed.Store(false)
		_, _ = l.Write(l.nack)
		l.sent.Add(1)
	}
	return n, err
}

// TestLinkRefusalAfterTheWriteHoldsTheRequest: a command whose frame went
// out and was answered by a link refusal may have been taken by the
// station, which takes the frame here. The command is held: its error does
// not wrap ErrNotSent, and an identical command returns ErrBusy and
// ErrPending without being sent, so the station takes the command once.
func TestLinkRefusalAfterTheWriteHoldsTheRequest(t *testing.T) {
	for _, mode := range []iec101.Mode{iec101.ModeUnbalanced, iec101.ModeBalanced} {
		t.Run(mode.String(), func(t *testing.T) {
			a, b := serialline.Pair()
			p := params(mode)
			nack, err := ft12.Frame{Kind: ft12.KindFixed, Addr: 3,
				Control: byte(link.SecondaryControl(link.FuncNack, false, false, mode == iec101.ModeBalanced))}.Encode(p.Link.FT12)
			if err != nil {
				t.Fatal(err)
			}
			end := &refusalFirst{ReadWriteCloser: b, nack: nack}
			var taken atomic.Int32
			s, err := server.New(end, server.Config{Params: p, LinkAddr: 3, Remote: 1, CommonAddr: ca, RetryInterval: 50 * time.Millisecond,
				Handler: server.HandlerFunc(func(s *server.Server, x *asdu.ASDU) {
					if x.Type == asdu.C_SC_NA_1 && x.Cause == asdu.CauseActivation {
						taken.Add(1) // the confirmation comes later
						return
					}
					(&station{}).HandleASDU(s, x)
				})})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = s.Close() }()
			c, err := client.New(a, client.Config{Params: p, LinkAddr: 3, OwnAddr: 1, RetryInterval: 50 * time.Millisecond,
				TestInterval: time.Hour, RequestTimeout: 5 * time.Second, AbandonTimeout: time.Minute})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = c.Close() }()
			ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
			defer cancel()
			if err := c.WaitUp(ctx); err != nil {
				t.Fatal(err)
			}
			cmd := asdu.SingleCommand{IOA: 700, Value: true}
			end.armed.Store(true)
			err = c.Command(ctx, ca, cmd)
			if end.sent.Load() != 1 {
				t.Fatalf("command: %v; the refusal was not sent", err)
			}
			if !errors.Is(err, link.ErrNack) || errors.Is(err, telecontrol.ErrNotSent) {
				t.Fatalf("command: %v, want link.ErrNack without ErrNotSent", err)
			}
			if err := c.WaitUp(ctx); err != nil {
				t.Fatal(err)
			}
			err = c.Command(ctx, ca, cmd)
			if !errors.Is(err, telecontrol.ErrBusy) || !errors.Is(err, telecontrol.ErrPending) {
				t.Fatalf("identical command: %v, want ErrBusy and ErrPending", err)
			}
			// What the station took has reached its handler by now: the
			// identical command was not sent.
			deadline := time.Now().Add(2 * time.Second)
			for taken.Load() == 0 && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
			}
			if n := taken.Load(); n != 1 {
				t.Fatalf("the station took the command %d times, want 1", n)
			}
		})
	}
}
