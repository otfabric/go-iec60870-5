// SPDX-License-Identifier: MIT

package client

// Phase is what a client's connection is doing on the way to being
// usable. It refines [iec104.StateConnecting], which covers the wait
// before an attempt as much as the attempt itself, so that a monitor can
// tell a connection that is being established, or is in its TLS handshake,
// from one that is waiting or not tried at all. [Client.State] stays the
// state the state handler is told; Phase is read with [Client.Phase].
type Phase uint8

// Phases of a connection.
const (
	// PhaseIdle: no connection and no attempt to come: never connected,
	// failed without reconnection, or closed. A [Group] tries its
	// connections again by itself; [Group.Status] reports such a one as
	// PhaseWaiting.
	PhaseIdle Phase = iota
	// PhaseWaiting: the connection was lost or an attempt failed, and the
	// next attempt waits for its backoff delay ([WithReconnect]).
	PhaseWaiting
	// PhaseDialing: the transport connection is being established (the
	// [Dialer]).
	PhaseDialing
	// PhaseHandshaking: the TLS handshake is under way ([WithTLS]),
	// with the establishment check of [WithTLSCertPolicy]: the peer is
	// being authenticated.
	PhaseHandshaking
	// PhaseStarting: the connection is established and Connect is starting
	// data transfer (STARTDT) and, with [WithSecurity], waiting for the
	// secure session. Not usable yet.
	PhaseStarting
	// PhaseEstablished: the connection is established; [Client.State]
	// says whether data transfer is started on it.
	PhaseEstablished
)

// String returns "idle", "waiting", "dialing", "handshaking", "starting"
// or "established".
func (p Phase) String() string {
	switch p {
	case PhaseIdle:
		return "idle"
	case PhaseWaiting:
		return "waiting"
	case PhaseDialing:
		return "dialing"
	case PhaseHandshaking:
		return "handshaking"
	case PhaseStarting:
		return "starting"
	case PhaseEstablished:
		return "established"
	default:
		return "unknown"
	}
}

// Phase returns what the client's connection is doing now. Unlike
// [Client.State], which follows when the state handler has been told, it
// reads the connection itself: a connection that is lost and not yet
// reported is PhaseWaiting with [WithReconnect], PhaseIdle without. It
// takes no lock that a callback of the client holds and may be called from
// any of them.
func (c *Client) Phase() Phase {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return PhaseIdle
	}
	if c.phase == PhaseEstablished && (c.link == nil || c.link.Err() != nil) {
		if c.opts.reconnect != nil {
			return PhaseWaiting
		}
		return PhaseIdle
	}
	return c.phase
}

func (c *Client) setPhase(p Phase) {
	c.mu.Lock()
	c.phase = p
	c.mu.Unlock()
}

// Recovery is what a [Group] does about having no usable connection, from
// [Group.Status]. The switch handler is told nil at once when the active
// connection is lost and no standby can take over; Recovery says whether
// the group is recovering and how far it has got.
type Recovery uint8

// The recovery states of a group, from the nearest to a usable connection.
const (
	// RecoveryNotNeeded: a connection has data transfer started.
	RecoveryNotNeeded Recovery = iota
	// RecoveryTakeover: no connection has data transfer started, and a
	// standby is established: the group is starting data transfer on it.
	RecoveryTakeover
	// RecoveryAuthenticating: none is established, and at least one is in
	// its TLS handshake.
	RecoveryAuthenticating
	// RecoveryConnecting: none is established or in its TLS handshake,
	// and at least one is being dialed or started.
	RecoveryConnecting
	// RecoveryWaiting: no attempt is under way; the group tries again when
	// the backoff delay of a connection has passed.
	RecoveryWaiting
	// RecoveryStopped: the group is closed, or not connected yet: nothing
	// is recovered.
	RecoveryStopped
)

// String returns "not needed", "takeover", "authenticating",
// "connecting", "waiting" or "stopped".
func (r Recovery) String() string {
	switch r {
	case RecoveryNotNeeded:
		return "not needed"
	case RecoveryTakeover:
		return "takeover"
	case RecoveryAuthenticating:
		return "authenticating"
	case RecoveryConnecting:
		return "connecting"
	case RecoveryWaiting:
		return "waiting"
	case RecoveryStopped:
		return "stopped"
	default:
		return "unknown"
	}
}

// PathStatus is one connection of a [GroupStatus].
type PathStatus struct {
	Client *Client
	// Phase is the connection's [Client.Phase]; PhaseIdle while the group
	// runs is reported as PhaseWaiting, because the group dials it again.
	Phase Phase
	// Started reports whether data transfer is started on the connection.
	Started bool
}

// GroupStatus is a snapshot of a [Group], from [Group.Status].
type GroupStatus struct {
	// Active is [Group.Active]: the connection with data transfer started,
	// nil when there is none.
	Active *Client
	// Recovery summarises the paths.
	Recovery Recovery
	// Paths are the connections, in the order of the addresses.
	Paths []PathStatus
}

// Status returns what the group's connections are doing: whether one is
// usable and, when none is, whether a standby is being established or
// authenticated, or the group waits for its next attempt. It reads the
// connections themselves, as the group does, and may be called from any
// callback, the switch handler included. It is an observation only: it
// starts and stops nothing.
func (g *Group) Status() GroupStatus {
	g.stateMu.Lock()
	running := g.started && !g.closed
	g.stateMu.Unlock()
	st := GroupStatus{Active: g.Active(), Paths: make([]PathStatus, len(g.clients))}
	var standby, handshaking, connecting, started bool
	for i, c := range g.clients {
		established, on := c.transfer()
		ph := c.Phase()
		if ph == PhaseIdle && running {
			ph = PhaseWaiting
		}
		st.Paths[i] = PathStatus{Client: c, Phase: ph, Started: on}
		switch {
		case on:
			started = true
		case established && ph == PhaseEstablished:
			standby = true
		case ph == PhaseHandshaking:
			handshaking = true
		case ph == PhaseDialing, ph == PhaseStarting:
			connecting = true
		}
	}
	switch {
	case !running:
		st.Recovery = RecoveryStopped
	case started:
		st.Recovery = RecoveryNotNeeded
	case standby:
		st.Recovery = RecoveryTakeover
	case handshaking:
		st.Recovery = RecoveryAuthenticating
	case connecting:
		st.Recovery = RecoveryConnecting
	default:
		st.Recovery = RecoveryWaiting
	}
	return st
}
