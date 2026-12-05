// SPDX-License-Identifier: MIT

package iec103

import "errors"

// Sentinel errors of the controlling and the controlled station; test with
// errors.Is.
var (
	// ErrClosed reports an operation on a closed client or server.
	ErrClosed = errors.New("iec103: closed")
	// ErrCallbackExited reports a client or server stopped because an application
	// callback ended the goroutine it ran on (runtime.Goexit) instead of
	// returning; Err reports it wrapped in ErrClosed.
	ErrCallbackExited = errors.New("iec103: callback ended its goroutine")
	// ErrDecisionEnded reports a decision of a server's Authorizer that
	// allowed a request after the server was closed or stopped. The
	// request is refused: nothing is handled or answered.
	ErrDecisionEnded = errors.New("iec103: decision returned after the server stopped")
	// ErrLinkDown reports an operation while the link is not initialized
	// (not yet, or no longer after the protection equipment stopped
	// answering).
	ErrLinkDown = errors.New("iec103: link not initialized")
	// ErrInvalidConfig reports a configuration a client or server cannot
	// be built with.
	ErrInvalidConfig = errors.New("iec103: invalid configuration")
	// ErrBusy reports a request while another of the same kind is pending:
	// clause 7.4.4 allows one command procedure at a time, clause 7.4.8.4
	// one generic read and one generic write, clause 7.4.7 one disturbance
	// data transfer; and the client runs one time synchronization and one
	// request for the list of recorded disturbances of a function type at
	// a time, as their answers carry nothing that tells which request they
	// answer.
	ErrBusy = errors.New("iec103: request of the same kind pending")
	// ErrPending reports a request refused because an earlier request
	// whose answers it could not tell apart ended before its answer, and
	// that answer may still come: the client takes it for the earlier
	// request, not for a new one. The client's errors wrap ErrBusy as
	// well. See Config.AbandonTimeout of the client.
	ErrPending = errors.New("iec103: an ended request of the same kind is still awaiting its answer")
	// ErrAnswerOverdue reports that the answer of a request that ended
	// before it did not arrive within the client's Config.AbandonTimeout:
	// the outcome of that request is unknown.
	ErrAnswerOverdue = errors.New("iec103: the answer of an ended request is overdue")
	// ErrNegative reports a negative answer: a negative acknowledgement of
	// a command (cause 21), of a generic write (cause 41), or a negative
	// end of a disturbance data transfer.
	ErrNegative = errors.New("iec103: negative answer")
	// ErrAborted reports a disturbance data transfer the protection
	// equipment aborted (clause 7.4.7, TOO 34, 37 or 40).
	ErrAborted = errors.New("iec103: transfer aborted by the protection equipment")
	// ErrInHandler reports a client request called on one of the client's
	// own goroutines, from its Handler or OnState, where the answer it
	// waits for cannot arrive: the link loop waits for that goroutine. The
	// request is not sent.
	ErrInHandler = errors.New("iec103: request from inside a handler")
	// ErrResultLimit reports a request whose answer has more ASDUs than
	// the client's Config.MaxResult allows: the request ends there, with
	// the answers so far.
	ErrResultLimit = errors.New("iec103: result limit reached")
	// ErrOverflow reports a request that missed answers: they arrived
	// faster than the request took them, beyond the 1024 ASDUs a request
	// buffers.
	ErrOverflow = errors.New("iec103: answers arrived faster than they were taken")
)

// State is the state of the link as seen by one station.
type State uint8

// Link states.
const (
	// StateDown: the link is not initialized.
	StateDown State = iota
	// StateUp: the link is initialized and user data flows.
	StateUp
	// StateClosed: the station was closed.
	StateClosed
)

// String returns "down", "up" or "closed".
func (s State) String() string {
	switch s {
	case StateDown:
		return "down"
	case StateUp:
		return "up"
	case StateClosed:
		return "closed"
	}
	return "unknown"
}
