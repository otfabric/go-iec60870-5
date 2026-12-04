// SPDX-License-Identifier: MIT

package client

import (
	"sync/atomic"
	"testing"

	"github.com/otfabric/go-iec60870-5/iec102"
)

// blockingLogger blocks its first Warnf until release is closed; later
// calls return at once.
type blockingLogger struct {
	calls   atomic.Int32
	in      chan struct{}
	release chan struct{}
}

func (*blockingLogger) Debugf(string, ...any) {}
func (*blockingLogger) Infof(string, ...any)  {}
func (*blockingLogger) Errorf(string, ...any) {}
func (l *blockingLogger) Warnf(string, ...any) {
	if l.calls.Add(1) == 1 {
		close(l.in)
		<-l.release
	}
}

// TestC3LoggerDoesNotHoldTheRequestSlot (row C3 of the callback matrix):
// a request logs what it dropped (here an undecodable ASDU) only after it
// gave the request slot up. A logger that blocks then holds that request's
// goroutine and nothing else: the next request is answered. Before, the
// entry was logged while the slot was held, and the next request waited
// for the logger.
func TestC3LoggerDoesNotHoldTheRequestSlot(t *testing.T) {
	log := &blockingLogger{in: make(chan struct{}), release: make(chan struct{})}
	st := &station{answers: [][]byte{{0xFF}, enc(t, iec102.New(iec102.CauseRequest, 1, 0, iec102.SystemTime{}))}}
	c := start(t, st, func(cfg *Config) { cfg.Logger = log })
	first := make(chan error, 1)
	go func() { _, err := c.ReadTime(tctx(t)); first <- err }()
	within(t, log.in, "the first request to log")
	if _, err := c.ReadTime(tctx(t)); err != nil {
		t.Fatalf("second request while the logger blocks: %v", err)
	}
	close(log.release)
	if err := within(t, first, "the first request"); err != nil {
		t.Fatal(err)
	}
}
