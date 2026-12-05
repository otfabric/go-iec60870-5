// SPDX-License-Identifier: MIT

package client

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"
	"github.com/otfabric/go-iec60870-5/iec101"
)

// Before the link is up every request returns ErrLinkDown at once, without
// sending: the station behind the silent pipe never answers the link reset.
func TestRequestsBeforeLinkUpReturnErrLinkDown(t *testing.T) {
	a, b := net.Pipe()
	defer func() { _ = b.Close() }()
	go func() { // drain the link resets the client sends
		buf := make([]byte, 256)
		for {
			if _, err := b.Read(buf); err != nil {
				return
			}
		}
	}()
	c, err := New(a, Config{Params: iec101.DefaultParams(), LinkAddr: 3, RetryInterval: 10 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if s := c.State(); s != iec101.StateDown {
		t.Fatalf("State %v, want StateDown", s)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := asdu.SingleCommand{IOA: 2, Value: true}
	for name, call := range map[string]func() error{
		"CounterInterrogate": func() error { _, err := c.CounterInterrogate(ctx, 1, 5, 0); return err },
		"Deactivate":         func() error { return c.Deactivate(ctx, 1, cmd) },
		"ResetProcess":       func() error { return c.ResetProcess(ctx, 1, 1) },
		"MeasureDelay":       func() error { _, err := c.MeasureDelay(ctx, 1); return err },
	} {
		if err := call(); !errors.Is(err, iec101.ErrLinkDown) {
			t.Errorf("%s: %v, want ErrLinkDown", name, err)
		}
	}
}
