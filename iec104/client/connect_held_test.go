// SPDX-License-Identifier: MIT

package client_test

import (
	"context"
	"crypto/x509/pkix"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	iec104 "github.com/otfabric/go-iec60870-5/iec104"
	"github.com/otfabric/go-iec60870-5/iec104/client"
	"github.com/otfabric/go-iec60870-5/iec104/internal/testutil"
	"github.com/otfabric/go-iec60870-5/sec"
)

// A Connect that fails after the link is up returns at once, also while
// the state handler, called on the link's dispatcher for "started", is
// held by the application: it does not wait for that callback. Here the
// secure session does not come up within Connect's deadline (the station
// confirms STARTDT and ignores the rest). The close still waits for the
// held callback.
func TestConnectFailureDoesNotWaitForTheStateHandler(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		t.Cleanup(func() { _ = conn.Close() })
		// STARTDT act is the first frame: confirm it, then read the rest.
		act := make([]byte, 6)
		if _, err := io.ReadFull(conn, act); err != nil {
			return
		}
		_, _ = conn.Write([]byte{0x68, 0x04, 0x0B, 0x00, 0x00, 0x00})
		_, _ = io.Copy(io.Discard, conn)
	}()

	stationID, err := sec.NewIdentity(sec.IdentityOptions{Subject: pkix.Name{CommonName: "station"}})
	if err != nil {
		t.Fatal(err)
	}
	ownID, err := sec.NewIdentity(sec.IdentityOptions{Subject: pkix.Name{CommonName: "scada"}})
	if err != nil {
		t.Fatal(err)
	}
	ep, err := sec.New(sec.Config{Role: sec.Controlling, AssociationID: 7, Identity: ownID, Trust: stationID.Pin(),
		CommonAddr: 1, Settings: sec.Settings{ReplyTimeout: time.Second, RequestTimeout: 3 * time.Second}})
	if err != nil {
		t.Fatal(err)
	}

	held, release := make(chan struct{}, 1), make(chan struct{})
	c, err := client.New(ln.Addr().String(), client.WithParams(testutil.Params()), client.WithSecurity(ep),
		client.WithStateHandler(func(s iec104.State, _ error) {
			if s == iec104.StateStarted {
				select {
				case held <- struct{}{}:
					<-release // the application holds the link's dispatcher
				default:
				}
			}
		}))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- c.Connect(ctx) }()
	select {
	case <-held:
	case <-time.After(5 * time.Second):
		t.Fatal("the state handler was not told of the started link")
	}
	returned := false
	select {
	case err := <-done:
		returned = true
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Connect: %v, want the deadline", err)
		}
	case <-time.After(3 * time.Second):
		t.Error("Connect still waits for the held state handler 3 s after its deadline")
	}
	close(release)
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if !returned {
		// Connect returns once the handler is released; the wait was
		// reported above.
		t.Logf("Connect after the release: %v", <-done)
	}
}
