// SPDX-License-Identifier: MIT

package server_test

import (
	"errors"
	"net"
	"testing"

	"github.com/otfabric/go-iec60870-5/iec104/internal/testutil"
	"github.com/otfabric/go-iec60870-5/iec104/server"
)

// failingCloseListener is a stubListener whose Close fails.
type failingCloseListener struct {
	*stubListener
	err error
}

func (l *failingCloseListener) Close() error {
	_ = l.stubListener.Close()
	return l.err
}

// Close returns the error of closing a listener, the first one, and a
// second Close returns nil.
func TestCloseReturnsTheListenersError(t *testing.T) {
	srv, err := server.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	want := errors.New("listener close failed")
	ln := &failingCloseListener{stubListener: newStubListener(), err: want}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()
	testutil.Eventually(t, "Serve has the listener", func() bool { return srv.Addr() != nil })
	if err := srv.Close(); !errors.Is(err, want) {
		t.Errorf("Close = %v, want the listener's error", err)
	}
	if err := srv.Close(); err != nil {
		t.Errorf("second Close = %v, want nil", err)
	}
	if err := <-served; !errors.Is(err, server.ErrServerClosed) {
		t.Errorf("Serve = %v, want ErrServerClosed", err)
	}
}

var _ net.Listener = (*failingCloseListener)(nil)
