// SPDX-License-Identifier: MIT

package server

import (
	"crypto/tls"
	"errors"
	"net"
	"testing"
)

// A connection accepted while the server closes is rejected and reported
// as RejectServerClosed: after a plain accept, and before a TLS handshake.
func TestAcceptAfterCloseRejects(t *testing.T) {
	for _, opts := range [][]Option{nil, {WithTLS(&tls.Config{})}} {
		var got []ConnectionEvent
		srv, err := New(nil, append(opts, WithObserver(Observer{Connection: func(ev ConnectionEvent) { got = append(got, ev) }}))...)
		if err != nil {
			t.Fatal(err)
		}
		if err := srv.Close(); err != nil {
			t.Fatal(err)
		}
		local, remote := net.Pipe()
		srv.accept(local)
		_ = remote.Close()
		if len(got) != 1 || got[0].Reason != RejectServerClosed || !errors.Is(got[0].Err, ErrServerClosed) || got[0].Group != "default" {
			t.Fatalf("TLS %v: events %+v", opts != nil, got)
		}
	}
}
