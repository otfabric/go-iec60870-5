// SPDX-License-Identifier: MIT

package server_test

import (
	"context"
	"crypto/x509/pkix"
	"errors"
	"testing"
	"time"

	iec60870 "github.com/otfabric/go-iec60870-5"
	"github.com/otfabric/go-iec60870-5/asdu"
	iec104 "github.com/otfabric/go-iec60870-5/iec104"
	"github.com/otfabric/go-iec60870-5/iec104/client"
	"github.com/otfabric/go-iec60870-5/iec104/server"
	"github.com/otfabric/go-iec60870-5/sec"
)

// A request the roles of the IEC 62351-5 association do not permit is
// refused before the authorizer and observed as OutcomeNotPermitted.
func TestObserverNotPermittedByRoles(t *testing.T) {
	srvID, err := sec.NewIdentity(sec.IdentityOptions{Subject: pkix.Name{CommonName: "station"}})
	if err != nil {
		t.Fatal(err)
	}
	cliID, err := sec.NewIdentity(sec.IdentityOptions{Subject: pkix.Name{CommonName: "scada"}})
	if err != nil {
		t.Fatal(err)
	}
	settings := sec.Settings{ReplyTimeout: time.Second, RequestTimeout: 3 * time.Second}
	var f facts
	asked := 0
	_, addr := serve(t, server.HandlerFunc(confirmAll), server.WithLogger(iec60870.NopLogger()), server.WithObserver(f.observer()),
		server.WithAuthorizer(func(context.Context, server.Request) error { asked++; return nil }),
		server.WithSecurity(func(string, uint16) (*sec.Endpoint, error) {
			return sec.New(sec.Config{Role: sec.Controlled, AssociationID: 9, Identity: srvID, Trust: cliID.Pin(),
				CommonAddr: 1, Settings: settings, Roles: []sec.AccessRole{sec.RoleViewer}})
		}))
	ep, err := sec.New(sec.Config{Role: sec.Controlling, AssociationID: 7, Identity: cliID, Trust: srvID.Pin(),
		CommonAddr: 1, DataProtection: sec.AES256GCM, Settings: settings})
	if err != nil {
		t.Fatal(err)
	}
	c := connect(t, addr, client.WithSecurity(ep))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err = c.Command(ctx, 1, asdu.SingleCommand{IOA: 1})
	var neg *iec104.NegativeError
	if !errors.As(err, &neg) || neg.Cause() != asdu.CauseNotAuthorized {
		t.Fatalf("Command: %v, want not authorized", err)
	}
	if got := f.requests(server.OutcomeNotPermitted); len(got) != 1 || !errors.Is(got[0].Err, sec.ErrNotPermitted) {
		t.Fatalf("not permitted %+v", got)
	}
	if asked != 0 {
		t.Fatal("the authorizer was asked for what the roles refused")
	}
}
