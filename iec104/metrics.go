// SPDX-License-Identifier: MIT

package iec104

import (
	"net"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"
	"github.com/otfabric/go-iec60870-5/iec104/apci"
)

// Metrics is an optional callback interface for observing connections and
// traffic of a client or a server. A nil Metrics disables collection.
//
// The methods are never called on a goroutine of the protocol: the client
// or server queues each call on a goroutine of its own, which makes them
// one at a time, in order. The queue holds 1024 calls; a call that finds
// it full is dropped and counted (DroppedObservations of the client,
// group or server). A method that blocks delays only later calls, and
// Close does not wait for it. The frame given to OnFrameSent and
// OnFrameReceived is a copy that the method may keep. Close may be called
// from a method; it waits for the station as from any other goroutine
// that is not one of its callbacks. To have every queued call made, for
// example before reading the counts after Close, call FlushObservations
// of the client, group or server with a context that bounds the wait.
//
// Embed [NopMetrics] to implement only the callbacks you need and to stay
// compatible when methods are added.
type Metrics interface {
	// OnConnect is called when a transport connection is established.
	OnConnect(remote net.Addr)

	// OnDisconnect is called when a connection ends. err is nil when the
	// application closed it.
	OnDisconnect(remote net.Addr, err error)

	// OnFrameSent is called after an APDU was written. size is its length
	// on the wire in octets.
	OnFrameSent(remote net.Addr, f apci.Frame, size int)

	// OnFrameReceived is called for every APDU read from the peer.
	OnFrameReceived(remote net.Addr, f apci.Frame, size int)

	// OnDecodeError is called when a received ASDU could not be decoded
	// and was dropped.
	OnDecodeError(remote net.Addr, err error)
}

// NopMetrics is a [Metrics] that does nothing. Embed it in your own type.
type NopMetrics struct{}

// OnConnect does nothing.
func (NopMetrics) OnConnect(net.Addr) {}

// OnDisconnect does nothing.
func (NopMetrics) OnDisconnect(net.Addr, error) {}

// OnFrameSent does nothing.
func (NopMetrics) OnFrameSent(net.Addr, apci.Frame, int) {}

// OnFrameReceived does nothing.
func (NopMetrics) OnFrameReceived(net.Addr, apci.Frame, int) {}

// OnDecodeError does nothing.
func (NopMetrics) OnDecodeError(net.Addr, error) {}

// RequestMetrics is an optional extension of [Metrics] for a client. When
// the value given to client.WithMetrics also implements it, the client
// reports every request method call (Interrogate, Command, Read, ...).
//
// The callbacks are request-level: OnRequest fires once before the first
// attempt and OnRequestDone once with the final outcome, whose duration
// includes retries and their delays. OnRetry fires for each attempt that
// failed and will be repeated.
//
// remote is the address of the station, or nil while the client has never
// been connected. It is called as the methods of [Metrics] are.
type RequestMetrics interface {
	// OnRequest is called before a request is sent.
	OnRequest(remote net.Addr, t asdu.TypeID, ca asdu.CommonAddr)

	// OnRequestDone is called with the final outcome. err is nil on
	// success; classify failures with errors.Is and errors.As
	// (*NegativeError, context.DeadlineExceeded, ErrConnectionLost, ...).
	OnRequestDone(remote net.Addr, t asdu.TypeID, ca asdu.CommonAddr, duration time.Duration, err error)

	// OnRetry is called when attempt (1 for the first) failed with err and
	// the request is about to be tried again.
	OnRetry(remote net.Addr, t asdu.TypeID, ca asdu.CommonAddr, attempt int, err error)
}

// HandlerMetrics is an optional extension of [Metrics] for a server. When
// the value given to server.WithMetrics also implements it, the server
// reports every ASDU it passed to the Handler and how long the handler took.
// It is called as the methods of [Metrics] are.
type HandlerMetrics interface {
	// OnHandled is called after the handler returned, or panicked.
	OnHandled(remote net.Addr, t asdu.TypeID, cause asdu.Cause, duration time.Duration)
}
