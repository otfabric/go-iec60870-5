// SPDX-License-Identifier: MIT

package client

import (
	"context"
	"errors"
	"testing"

	"github.com/otfabric/go-iec60870-5/iec101"
	"github.com/otfabric/go-iec60870-5/link"
	"github.com/otfabric/go-iec60870-5/telecontrol"
)

// The outcome of a link exchange that the poller or the supervisor started:
// what data flow control held back was not sent (ErrNotSent, not held); a
// frame that went out and was refused by a link response is held, since the
// refusal may answer an earlier message; one that went out without its
// confirmation is ErrLinkDown wrapping the link error, and held; after
// Close every failure is ErrClosed.
func TestSentClassifiesTheLinkExchange(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := &Client{ctx: ctx}
	other := errors.New("other")
	for _, tc := range []struct {
		err     error
		want    []error
		notSent bool
	}{
		{nil, nil, false},
		{link.ErrNack, []error{link.ErrNack}, false},
		{link.ErrNotFunctioning, []error{link.ErrNotFunctioning}, false},
		{link.ErrNotImplemented, []error{link.ErrNotImplemented}, false},
		{link.ErrDataFlow, []error{link.ErrDataFlow}, true},
		{link.ErrNoData, []error{link.ErrNoData}, true},
		{link.ErrTimeout, []error{iec101.ErrLinkDown, link.ErrTimeout}, false},
		{link.ErrClosed, []error{iec101.ErrLinkDown, link.ErrClosed}, false},
		{other, []error{other}, false},
	} {
		got := c.sent(tc.err)
		if tc.err == nil {
			if got != nil {
				t.Errorf("sent(nil) = %v, want nil", got)
			}
			continue
		}
		for _, w := range tc.want {
			if !errors.Is(got, w) {
				t.Errorf("sent(%v) = %v, want it to wrap %v", tc.err, got, w)
			}
		}
		if errors.Is(got, telecontrol.ErrNotSent) != tc.notSent {
			t.Errorf("sent(%v) = %v: wraps ErrNotSent %v, want %v", tc.err, got, !tc.notSent, tc.notSent)
		}
	}
	cancel() // closed
	if got := c.sent(link.ErrTimeout); !errors.Is(got, iec101.ErrClosed) || errors.Is(got, iec101.ErrLinkDown) {
		t.Errorf("sent after Close = %v, want ErrClosed", got)
	}
}
