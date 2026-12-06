// SPDX-License-Identifier: MIT

package server

import (
	"context"
	"errors"

	"github.com/otfabric/go-iec60870-5/asdu"
	"github.com/otfabric/go-iec60870-5/iec101"
	"github.com/otfabric/go-iec60870-5/internal/callback"
)

// Request is what [Config.Authorizer] decides: one control-direction ASDU
// of the controlling station, before the [Handler] sees it.
//
// The Authorizer is a decision point for every ASDU the station receives,
// in unbalanced and in balanced transmission alike: commands, set points,
// select and execute (each asked), interrogation, counter interrogation,
// read, clock synchronisation, reset process, test command, parameters
// and the file transfer (the call, select, acknowledgement and segment
// ASDUs F_SC_NA_1 .. F_SG_NA_1 and the directory, all of which the
// Handler serves). It is supplemental: it runs after the profile
// checks of Params.Strict and can only refuse what they let through.
// Without it every ASDU that passes them is handled. Not asked: the link
// procedures of IEC 60870-5-2 (reset of remote link, reset of user
// process, which discards the queued data, the request of link status,
// the polls of class 1 and 2 data), which the station answers as the
// standard requires of whoever asks on the line, and an ASDU that does
// not decode.
//
// It runs on the goroutine that calls the Handler; while it runs, later
// requests wait, and the link layer goes on answering the polls. ctx has no
// deadline and is cancelled when the server is closed or stops; a
// decision that returns nil after that has refused
// ([iec101.ErrDecisionEnded]) and nothing is handled. A decision that
// blocks holds the next requests until it returns or the server stops.
// The server sets no deadline of its own: how long a decision may take is
// the application's to say. Bound it inside the decision with
// context.WithTimeout on ctx, and refuse when that ends.
//
// A decision grants one ASDU; a time-tagged command is asked when it
// arrives. A non-nil error refuses: the ASDU is answered as [Refusal]
// says, and the error text is not sent. A decision that panics refuses
// the ASDU with the default answer and the station goes on; one that ends
// its goroutine (runtime.Goexit) stops the station with
// [iec101.ErrCallbackExited]. One that calls [Server.Close] has refused.
//
// The request is a description: ASDU is a copy, and changing it changes
// nothing the station executes. On a serial line the controlling station
// has no identity beyond the link address the configuration names.
type Request struct {
	// Seq is the number of the ASDU since the server started, from 1,
	// counting every decoded ASDU, also those the profile checks refused.
	Seq uint64
	// ASDU is the request with every information object it carries.
	ASDU *asdu.ASDU
}

// Refusal is an error an Authorizer returns to choose how a refused
// request is answered. Any other non-nil error refuses with the default
// answer: the request mirrored with the P/N bit set and, for an activation
// or deactivation, the cause of its confirmation (a negative confirmation,
// IEC 60870-5-101:2003 7.2.3); for any other cause the cause received,
// which the standard does not define for a refusal (an interpretation).
type Refusal struct {
	// Cause, when not zero, is the cause of transmission of the mirror,
	// sent with the P/N bit set, for example [asdu.CauseUnknownIOA].
	Cause asdu.Cause
	// Silent sends no answer: the request is discarded.
	Silent bool
}

// Error describes the refusal.
func (r *Refusal) Error() string {
	switch {
	case r.Silent:
		return "iec101: request refused, not answered"
	case r.Cause != 0:
		return "iec101: request refused with cause " + r.Cause.String()
	}
	return "iec101: request refused"
}

// Outcome is what became of an ASDU the controlling station sent. Each
// names the stage it reports and no later one: an ASDU allowed or passed
// is handed to the Handler, which may still refuse it; nothing here says
// that an answer was transmitted or anything executed.
type Outcome uint8

// The outcomes of a received ASDU.
const (
	// OutcomeUndecodable: the ASDU did not decode and was dropped; Err
	// says why and the other fields are zero.
	OutcomeUndecodable Outcome = iota + 1
	// OutcomeProfileRefused: the profile checks of Params.Strict refused
	// it; it was mirrored with the cause that fits, or dropped.
	OutcomeProfileRefused
	// OutcomePassed: no Authorizer is set; it is handed to the Handler.
	OutcomePassed
	// OutcomeAllowed: the Authorizer returned nil; it is handed to the
	// Handler.
	OutcomeAllowed
	// OutcomeRefused: the Authorizer returned Err; it was answered as
	// [Refusal] says, or discarded.
	OutcomeRefused
	// OutcomeFailed: the Authorizer panicked (refused with the default
	// answer) or ended its goroutine (the station stops).
	OutcomeFailed
	// OutcomeEnded: the Authorizer returned nil after the station stopped;
	// Err is [iec101.ErrDecisionEnded] and nothing was handled.
	OutcomeEnded
	// OutcomeDropped: the link layer accepted it (acknowledged the frame
	// that carried it), and the station was closed before the Handler
	// got it: it was not handled and nothing was answered. Err is
	// [iec101.ErrClosed], and Seq is zero. Reported by Close, after the
	// station's goroutines ended and before OnState(StateClosed).
	OutcomeDropped
)

// String returns the name of the outcome.
func (o Outcome) String() string {
	switch o {
	case OutcomeUndecodable:
		return "undecodable"
	case OutcomeProfileRefused:
		return "profile refused"
	case OutcomePassed:
		return "passed"
	case OutcomeAllowed:
		return "allowed"
	case OutcomeRefused:
		return "refused"
	case OutcomeFailed:
		return "failed"
	case OutcomeEnded:
		return "ended"
	case OutcomeDropped:
		return "dropped"
	}
	return "unknown"
}

// RequestEvent is the outcome of one ASDU, reported to [Config.OnRequest].
//
// OnRequest is called synchronously: for an undecodable ASDU on the link's
// reader, which delays the answers of the link layer, for
// [OutcomeDropped] on the goroutine that completes Close, and otherwise
// on the goroutine that calls the Handler, before it. It must return at
// once. One
// that panics is logged and changes nothing; the values are copies.
type RequestEvent struct {
	// Seq is [Request.Seq], zero for an undecodable ASDU. It keys one
	// request and is not a metric label.
	Seq uint64
	// Type, Cause, CommonAddr and IOA (of the first information object)
	// describe the ASDU; Negative and Test are its flags.
	Type       asdu.TypeID
	Cause      asdu.Cause
	CommonAddr asdu.CommonAddr
	IOA        asdu.IOA
	Negative   bool
	Test       bool
	Outcome    Outcome
	// Err is the decoding or profile error, the Authorizer's error, or why
	// the decision failed or ended.
	Err error
}

var errAuthorizerPanicked = errors.New("iec101: authorizer did not return normally")

func (s *Server) observe(seq uint64, a *asdu.ASDU, out Outcome, err error) {
	f := s.cfg.OnRequest
	if f == nil {
		return
	}
	ev := RequestEvent{Seq: seq, Outcome: out, Err: err}
	if a != nil {
		ev.Type, ev.Cause, ev.CommonAddr = a.Type, a.Cause, a.CommonAddr
		ev.Negative, ev.Test = a.Negative, a.Test
		if obj := a.First(); obj != nil {
			ev.IOA = obj.Address()
		}
	}
	_ = s.running.Call(s.log, "OnRequest", func() { f(ev) })
}

// decide reports whether a may be handled.
func (s *Server) decide(seq uint64, a *asdu.ASDU) bool {
	f := s.cfg.Authorizer
	if f == nil {
		if s.cfg.OnRequest != nil {
			s.observe(seq, a, OutcomePassed, nil)
		}
		return true
	}
	return s.authorize(f, seq, a)
}

// authorize asks the Authorizer about a and answers a refusal. It reports
// whether a may be handled.
func (s *Server) authorize(f func(context.Context, Request) error, seq uint64, a *asdu.ASDU) bool {
	req := Request{Seq: seq, ASDU: a.Clone()}
	var derr error
	normal := false
	defer func() {
		if !normal {
			s.observe(seq, a, OutcomeFailed, iec101.ErrCallbackExited)
		}
	}()
	cerr := s.running.Call(s.log, "Authorizer", func() { derr = f(s.ctx, req) })
	normal = true
	switch {
	case cerr != nil:
		s.log.Security().Warn("request refused: the authorizer did not return normally", "asdu", a.String())
		s.observe(seq, a, OutcomeFailed, errAuthorizerPanicked)
		s.refuse(a, nil)
		return false
	case s.ctx.Err() != nil:
		s.observe(seq, a, OutcomeEnded, iec101.ErrDecisionEnded)
		return false
	case derr != nil:
		s.log.Security().Info("request refused by the authorizer", "asdu", a.String(), "error", derr)
		s.observe(seq, a, OutcomeRefused, derr)
		s.refuse(a, derr)
		return false
	}
	s.observe(seq, a, OutcomeAllowed, nil)
	return true
}

// refuse answers a refused request as err selects (see [Refusal]).
func (s *Server) refuse(a *asdu.ASDU, err error) {
	// The error is the Authorizer's: its methods are application code.
	if r, ok := callback.As[*Refusal](s.log, "Authorizer error", err); ok {
		if r.Silent {
			return
		}
		if r.Cause != 0 {
			_ = s.Reply(a, r.Cause, true)
			return
		}
	}
	var cause asdu.Cause
	switch a.Cause {
	case asdu.CauseActivation:
		cause = asdu.CauseActivationCon
	case asdu.CauseDeactivation:
		cause = asdu.CauseDeactivationCon
	default:
		cause = a.Cause
	}
	_ = s.Reply(a, cause, true)
}
