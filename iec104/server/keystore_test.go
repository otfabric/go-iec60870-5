// SPDX-License-Identifier: MIT

package server_test

import (
	"context"
	"crypto/x509/pkix"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	iec60870 "github.com/otfabric/go-iec60870-5"
	"github.com/otfabric/go-iec60870-5/asdu"
	"github.com/otfabric/go-iec60870-5/iec104/client"
	"github.com/otfabric/go-iec60870-5/iec104/internal/testutil"
	"github.com/otfabric/go-iec60870-5/iec104/server"
	"github.com/otfabric/go-iec60870-5/internal/testutil/leakcheck"
	"github.com/otfabric/go-iec60870-5/sec"
)

// heldStore is a sec.KeyStore whose first Save waits for a gate.
type heldStore struct {
	sec.MemoryStore
	once    sync.Once
	entered chan struct{}
	gate    chan struct{}
}

func (h *heldStore) Save(s sec.State) error {
	held := false
	h.once.Do(func() { held = true })
	if held {
		close(h.entered)
		<-h.gate
	}
	return h.MemoryStore.Save(s)
}

// TestC11ServerCloseWhileKeyStoreSaveIsHeld: Server.Close returns while
// the association's KeyStore.Save does not, within SaveTimeout; the save is
// counted as abandoned and its goroutine is the only one left. When it
// returns, the association is reconciled and nothing is left.
func TestC11ServerCloseWhileKeyStoreSaveIsHeld(t *testing.T) {
	check := leakcheck.Check(t)
	srvID, err := sec.NewIdentity(sec.IdentityOptions{Subject: pkix.Name{CommonName: "station"}})
	if err != nil {
		t.Fatal(err)
	}
	cliID, err := sec.NewIdentity(sec.IdentityOptions{Subject: pkix.Name{CommonName: "scada"}})
	if err != nil {
		t.Fatal(err)
	}
	store := &heldStore{entered: make(chan struct{}), gate: make(chan struct{})}
	made := make(chan *sec.Endpoint, 1)
	srv, err := server.New(server.HandlerFunc(func(*server.Session, *asdu.ASDU) {}),
		server.WithParams(testutil.Params()), server.WithLogger(iec60870.NopLogger()),
		server.WithSecurity(func(string, uint16) (*sec.Endpoint, error) {
			ep, err := sec.New(sec.Config{Role: sec.Controlled, AssociationID: 9, Identity: srvID, Trust: cliID.Pin(),
				CommonAddr: 1, Store: store, Settings: sec.Settings{SaveTimeout: 100 * time.Millisecond}})
			if err == nil {
				made <- ep
			}
			return ep, err
		}))
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()

	ctl, err := sec.New(sec.Config{Role: sec.Controlling, AssociationID: 7, Identity: cliID, Trust: srvID.Pin(), CommonAddr: 1})
	if err != nil {
		t.Fatal(err)
	}
	dialed := make(chan *client.Client, 1)
	go func() {
		// Not established while the station's save is held.
		c, _ := client.Dial(context.Background(), ln.Addr().String(), client.WithParams(testutil.Params()),
			client.WithLogger(iec60870.NopLogger()), client.WithSecurity(ctl))
		dialed <- c
	}()
	<-store.entered
	ep := <-made

	if err := srv.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-served; !errors.Is(err, server.ErrServerClosed) {
		t.Fatalf("Serve: %v", err)
	}
	if st := ep.Status(); st.SavesAbandoned != 1 || !st.StoreUncertain {
		t.Fatalf("after Close: %+v; want one save abandoned and the store uncertain", st)
	}
	changed := ep.Changed()
	close(store.gate)
	<-changed // reconciled
	if st := ep.Status(); st.SavesAbandoned != 0 || st.StoreUncertain {
		t.Fatalf("after the save returned: %+v", st)
	}
	if c := <-dialed; c != nil {
		_ = c.Close()
	}
	check()
}
