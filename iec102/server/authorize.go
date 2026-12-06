// SPDX-License-Identifier: MIT

package server

import (
	"bytes"
	"context"
	"errors"

	"github.com/otfabric/go-iec60870-5/iec102"
	"github.com/otfabric/go-iec60870-5/internal/callback"
)

// Request is what [Config.Authorizer] decides: one control-direction ASDU
// of the controlling station, before the server answers it or hands it to
// the [Handler].
//
// The Authorizer is a decision point for every ASDU addressed to the
// station's common address: the reads the server answers itself (C_RD_NA_2,
// C_TI_NA_2, the reads of integrated totals C_CI_NA_2 .. C_CI_NU_2 and of
// single points C_SP_NA_2, C_SP_NB_2) and every other ASDU, which goes to
// the Handler (the REE profile's session, clock setting and tariff
// requests, private types). It is supplemental: an ASDU to another common
// address is refused with cause 16 without asking it, and without it every
// ASDU is served. Not asked: the link procedures of IEC 60870-5-2 (reset
// of remote link, which empties the class 2 queue, the request of link
// status, the polls of class 2 data), which the station answers to
// whoever asks on the line, and an ASDU that does not decode.
//
// It runs on the goroutine that serves the requests; while it runs, later
// requests wait, and the link layer goes on answering the polls. ctx has no
// deadline and is cancelled when the server is closed or stops; a decision
// that returns nil after that has refused ([iec102.ErrDecisionEnded]) and
// nothing is served. A decision that blocks holds the next requests until
// it returns or the server stops.
// The server sets no deadline of its own: how long a decision may take is
// the application's to say. Bound it inside the decision with
// context.WithTimeout on ctx, and refuse when that ends.
//
// A decision grants one ASDU. A non-nil error refuses: the ASDU is
// answered as [Refusal] says, and the error text is not sent. A decision
// that panics refuses the ASDU with the default answer and the station
// goes on; one that ends its goroutine (runtime.Goexit) stops the station
// with [iec102.ErrCallbackExited]. One that calls [Server.Close] has
// refused.
//
// The request is a description: ASDU is a copy, decoded anew, and
// changing it changes nothing the station serves. On a serial line the
// controlling station has no identity beyond the link address the
// configuration names.
type Request struct {
	// Seq is the number of the ASDU since the server started, from 1,
	// counting every decoded ASDU.
	Seq uint64
	// ASDU is the request.
	ASDU *iec102.ASDU
}

// Refusal is an error an Authorizer returns to choose how a refused
// request is answered. Any other non-nil error refuses with the default
// answer: the request mirrored with the P/N bit set and, for an activation
// or deactivation, the cause of its confirmation (a negative
// confirmation); for any other cause the cause received. The companion
// standard has no cause for a refused authorization: this answer is an
// interpretation.
type Refusal struct {
	// Cause, when not zero, is the cause of transmission of the mirror,
	// sent as given: one of the causes of refusal 13..18, for example
	// [iec102.CauseUnknownType], or a cause with [iec102.CauseNegative].
	Cause iec102.Cause
	// Silent sends no answer: the request is discarded.
	Silent bool
}

// Error describes the refusal.
func (r *Refusal) Error() string {
	switch {
	case r.Silent:
		return "iec102: request refused, not answered"
	case r.Cause != 0:
		return "iec102: request refused with cause " + r.Cause.String()
	}
	return "iec102: request refused"
}

// Outcome is what became of an ASDU the controlling station sent. Each
// names the stage it reports and no later one: an ASDU allowed or passed
// is served or handed to the Handler, which may still refuse it; nothing
// here says that an answer was transmitted.
type Outcome uint8

// The outcomes of a received ASDU.
const (
	// OutcomeUndecodable: the ASDU did not decode and was dropped; Err
	// says why and the other fields are zero.
	OutcomeUndecodable Outcome = iota + 1
	// OutcomeUnknownCommonAddr: the ASDU is for another common address
	// and was refused with cause 16, without asking the Authorizer.
	OutcomeUnknownCommonAddr
	// OutcomePassed: no Authorizer is set; it is served.
	OutcomePassed
	// OutcomeAllowed: the Authorizer returned nil; it is served.
	OutcomeAllowed
	// OutcomeRefused: the Authorizer returned Err; it was answered as
	// [Refusal] says, or discarded.
	OutcomeRefused
	// OutcomeFailed: the Authorizer panicked (refused with the default
	// answer) or ended its goroutine (the station stops).
	OutcomeFailed
	// OutcomeEnded: the Authorizer returned nil after the station stopped;
	// Err is [iec102.ErrDecisionEnded] and nothing was served.
	OutcomeEnded
)

// String returns the name of the outcome.
func (o Outcome) String() string {
	switch o {
	case OutcomeUndecodable:
		return "undecodable"
	case OutcomeUnknownCommonAddr:
		return "unknown common address"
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
	}
	return "unknown"
}

// RequestEvent is the outcome of one ASDU, reported to [Config.OnRequest].
//
// OnRequest is called synchronously on the goroutine that serves the
// requests, before the ASDU is served. It must return at once. One that
// panics is logged and changes nothing; the values are copies.
type RequestEvent struct {
	// Seq is [Request.Seq], zero for an undecodable ASDU. It keys one
	// request and is not a metric label.
	Seq uint64
	// Type, Cause, CommonAddr and Record describe the ASDU.
	Type       iec102.TypeID
	Cause      iec102.Cause
	CommonAddr uint16
	Record     uint8
	Outcome    Outcome
	// Err is the decoding error, the Authorizer's error, or why the
	// decision failed or ended.
	Err error
}

var errAuthorizerPanicked = errors.New("iec102: authorizer did not return normally")

func (s *Server) observe(seq uint64, a *iec102.ASDU, out Outcome, err error) {
	f := s.cfg.OnRequest
	if f == nil {
		return
	}
	ev := RequestEvent{Seq: seq, Outcome: out, Err: err}
	if a != nil {
		ev.Type, ev.Cause, ev.CommonAddr, ev.Record = a.Type, a.Cause, a.CommonAddr, a.Record
	}
	_ = s.running.Call(s.log, "OnRequest", func() { f(ev) })
}

// decide reports whether a, decoded from data, may be served.
func (s *Server) decide(seq uint64, data []byte, a *iec102.ASDU) bool {
	if a.CommonAddr != s.cfg.CommonAddr {
		s.observe(seq, a, OutcomeUnknownCommonAddr, nil)
		return true // serve refuses it with cause 16
	}
	f := s.cfg.Authorizer
	if f == nil {
		if s.cfg.OnRequest != nil {
			s.observe(seq, a, OutcomePassed, nil)
		}
		return true
	}
	return s.authorize(f, seq, data, a)
}

// authorize asks the Authorizer about a and answers a refusal.
func (s *Server) authorize(f func(context.Context, Request) error, seq uint64, data []byte, a *iec102.ASDU) bool {
	cp, err := iec102.Decode(bytes.Clone(data), s.cfg.Params)
	if err != nil { // decoded once already
		cp = a
	}
	req := Request{Seq: seq, ASDU: cp}
	var derr error
	normal := false
	defer func() {
		if !normal {
			s.observe(seq, a, OutcomeFailed, iec102.ErrCallbackExited)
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
		s.observe(seq, a, OutcomeEnded, iec102.ErrDecisionEnded)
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
func (s *Server) refuse(a *iec102.ASDU, err error) {
	// The error is the Authorizer's: its methods are application code.
	if r, ok := callback.As[*Refusal](s.log, "Authorizer error", err); ok {
		if r.Silent {
			return
		}
		if r.Cause != 0 {
			_ = s.Mirror(a, r.Cause)
			return
		}
	}
	var cause iec102.Cause
	switch a.Cause.Code() {
	case iec102.CauseActivation:
		cause = iec102.CauseActivationCon
	case iec102.CauseDeactivation:
		cause = iec102.CauseDeactivationCon
	default:
		cause = a.Cause.Code()
	}
	_ = s.Mirror(a, cause|iec102.CauseNegative|a.Cause&iec102.CauseTest)
}
