// SPDX-License-Identifier: MIT

package server_test

import (
	"context"
	"errors"
	"testing"
	"time"

	iec104 "github.com/otfabric/go-iec60870-5/iec104"
	"github.com/otfabric/go-iec60870-5/iec104/client"
	"github.com/otfabric/go-iec60870-5/iec104/internal/testutil"
	"github.com/otfabric/go-iec60870-5/iec104/server"
	"github.com/otfabric/go-iec60870-5/internal/testutil/leakcheck"
)

// C7: a Revalidate that answers at establishment only after its context
// ended (t0 of the station passed) does not allow the connection: it is
// rejected as RejectTLSCertificate, with the context's error, and no
// session is opened, whatever Revalidate returned.
func TestC7LateAllowAtEstablishmentRefuses(t *testing.T) {
	t.Cleanup(leakcheck.Check(t))
	pki := testutil.NewPKI(t)
	now := time.Now()
	cert := pki.Issue(t, now.Add(-time.Hour), now.Add(time.Hour))
	srvCfg, cliCfg := mutualTLS(t, pki, cert)
	params := testutil.Params()
	params.T0 = 100 * time.Millisecond
	var seen conns
	var facts certFacts
	srv := newServer(t, server.WithParams(params), server.WithTLS(srvCfg),
		server.WithObserver(server.Observer{Connection: seen.add}),
		server.WithTLSCertPolicy(iec104.TLSCertPolicy{
			Revalidate: func(ctx context.Context, _ iec104.TLSCheck) error {
				<-ctx.Done()
				return nil // allowed, but too late
			},
			OnEvent: facts.add,
		}))
	addr := listen(t, srv)
	if c, err := client.Dial(context.Background(), addr, client.WithParams(testutil.Params()), client.WithTLS(cliCfg)); err == nil {
		_ = c.Close()
		t.Fatal("connected")
	}
	var ev server.ConnectionEvent
	testutil.Eventually(t, "the rejection", func() bool {
		var ok bool
		ev, ok = seen.find(server.ConnectionRejected)
		return ok
	})
	if ev.Reason != server.RejectTLSCertificate || !errors.Is(ev.Err, iec104.ErrTLSCertificateRefused) ||
		!errors.Is(ev.Err, context.DeadlineExceeded) {
		t.Errorf("rejection %+v", ev)
	}
	if _, ok := seen.find(server.ConnectionOpened); ok {
		t.Error("a session was opened")
	}
	if f, ok := facts.find(iec104.TLSCertRefused); !ok || !errors.Is(f.Err, context.DeadlineExceeded) {
		t.Errorf("fact %+v", f)
	}
	if err := srv.Close(); err != nil {
		t.Error(err)
	}
}
