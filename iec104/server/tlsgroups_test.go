// SPDX-License-Identifier: MIT

package server_test

import (
	"crypto/tls"
	"log/slog"
	"strings"
	"testing"

	iec60870 "github.com/otfabric/go-iec60870-5"

	"github.com/otfabric/go-iec60870-5/iec104/server"
	"github.com/otfabric/go-iec60870-5/internal/lane"
)

// New says once, as a warning, that redundancy groups switch only to
// connections with a verified TLS client certificate when the tls.Config
// of WithTLS does not require one, and refuses nothing. A tls.Config with
// GetConfigForClient chooses per connection, so its own ClientAuth says
// nothing and there is no warning.
func TestNewWarnsOfGroupsWithoutVerifiedClientCertificates(t *testing.T) {
	const msg = "redundancy groups switch only to connections with a verified TLS client certificate"
	groups := server.WithRedundancyGroups(server.RedundancyGroup{Name: "scada"})
	perClient := func(*tls.ClientHelloInfo) (*tls.Config, error) { return nil, nil }
	for _, tc := range []struct {
		name   string
		tls    *tls.Config
		groups bool
		want   string // the client_auth of the warning, empty for none
	}{
		{"no client certificate", &tls.Config{ClientAuth: tls.NoClientCert}, true, "NoClientCert"},
		{"verified if given", &tls.Config{ClientAuth: tls.VerifyClientCertIfGiven}, true, "VerifyClientCertIfGiven"},
		{"any client certificate", &tls.Config{ClientAuth: tls.RequireAnyClientCert}, true, "RequireAnyClientCert"},
		{"required and verified", &tls.Config{ClientAuth: tls.RequireAndVerifyClientCert}, true, ""},
		{"default group", &tls.Config{ClientAuth: tls.NoClientCert}, false, ""},
		{"per client", &tls.Config{ClientAuth: tls.NoClientCert, GetConfigForClient: perClient}, true, ""},
		{"without TLS", nil, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := &syncBuffer{}
			opts := []server.Option{server.WithLogger(iec60870.NewSlogLogger(slog.NewTextHandler(logs, nil)))}
			if tc.tls != nil {
				opts = append(opts, server.WithTLS(tc.tls))
			}
			if tc.groups {
				opts = append(opts, groups)
			}
			srv, err := server.New(nil, opts...)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			_ = srv.Close()
			server.FlushObservations(srv)
			lane.Settle()
			out := logs.String()
			n := strings.Count(out, msg)
			if tc.want == "" {
				if n != 0 {
					t.Errorf("a warning, want none:\n%s", out)
				}
				return
			}
			if n != 1 || !strings.Contains(out, `level=WARN msg="`+msg+`"`) || !strings.Contains(out, "client_auth="+tc.want) {
				t.Errorf("want one warning with client_auth=%s:\n%s", tc.want, out)
			}
		})
	}
}

// Without WithRedundancyGroups the default group's queue goes only to a
// connection with a verified client certificate: the first Enqueue warns
// once, as New does for declared groups, under the same condition; a later
// Enqueue does not, and a declared group is not warned about again.
func TestEnqueueWarnsOnceWithoutVerifiedClientCertificates(t *testing.T) {
	const msg = "redundancy groups switch only to connections with a verified TLS client certificate"
	for _, tc := range []struct {
		name   string
		tls    *tls.Config
		groups bool
		want   int
	}{
		{"no client certificate", &tls.Config{ClientAuth: tls.NoClientCert}, false, 1},
		{"verified if given", &tls.Config{ClientAuth: tls.VerifyClientCertIfGiven}, false, 1},
		{"required and verified", &tls.Config{ClientAuth: tls.RequireAndVerifyClientCert}, false, 0},
		{"per client", &tls.Config{ClientAuth: tls.NoClientCert,
			GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) { return nil, nil }}, false, 0},
		{"without TLS", nil, false, 0},
		{"declared groups, warned by New", &tls.Config{ClientAuth: tls.NoClientCert}, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := &syncBuffer{}
			opts := []server.Option{server.WithLogger(iec60870.NewSlogLogger(slog.NewTextHandler(logs, nil)))}
			if tc.tls != nil {
				opts = append(opts, server.WithTLS(tc.tls))
			}
			if tc.groups {
				opts = append(opts, server.WithRedundancyGroups(server.RedundancyGroup{Name: "scada"}))
			}
			srv := newServer(t, opts...)
			for i := range 2 {
				if err := srv.Enqueue(event(i)); err != nil {
					t.Fatalf("Enqueue: %v", err)
				}
			}
			server.FlushObservations(srv)
			lane.Settle()
			out := logs.String()
			if n := strings.Count(out, msg); n != tc.want {
				t.Fatalf("%d warnings, want %d:\n%s", n, tc.want, out)
			}
			if tc.want == 1 && !strings.Contains(out, "level=WARN") {
				t.Errorf("not logged as a warning:\n%s", out)
			}
		})
	}
}
