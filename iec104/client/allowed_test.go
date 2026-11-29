// SPDX-License-Identifier: MIT

package client_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"
	iec104 "github.com/otfabric/go-iec60870-5/iec104"
	"github.com/otfabric/go-iec60870-5/iec104/client"
	"github.com/otfabric/go-iec60870-5/iec104/internal/testutil"
)

// WithAllowedTypes refuses every other type before anything is sent, for
// the request methods and Send alike; with no types it allows nothing.
func TestWithAllowedTypes(t *testing.T) {
	st := newStation(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	c, err := client.Dial(ctx, st.addr, client.WithParams(testutil.Params()), client.WithAllowedTypes(asdu.C_IC_NA_1))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if _, err := c.Interrogate(ctx, stationCA, asdu.QOIStation); err != nil {
		t.Fatalf("allowed interrogation: %v", err)
	}
	if err := c.Command(ctx, stationCA, asdu.SingleCommand{IOA: 1}); !errors.Is(err, iec104.ErrTypeNotAllowed) {
		t.Fatalf("Command: %v, want ErrTypeNotAllowed", err)
	}
	if err := c.Send(ctx, asdu.New(asdu.CauseActivation, stationCA, asdu.SingleCommand{IOA: 1})); !errors.Is(err, iec104.ErrTypeNotAllowed) {
		t.Fatalf("Send: %v, want ErrTypeNotAllowed", err)
	}

	none, err := client.Dial(ctx, st.addr, client.WithParams(testutil.Params()), client.WithAllowedTypes())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = none.Close() }()
	if _, err := none.Interrogate(ctx, stationCA, asdu.QOIStation); !errors.Is(err, iec104.ErrTypeNotAllowed) {
		t.Fatalf("empty table: %v, want ErrTypeNotAllowed", err)
	}
}
