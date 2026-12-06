// SPDX-License-Identifier: MIT

package server

import (
	"bytes"
	"context"
	"errors"

	"github.com/otfabric/go-iec60870-5/iec103"
	"github.com/otfabric/go-iec60870-5/internal/callback"
)

// Request is what [Config.Authorizer] decides: one control-direction ASDU
// of the controlling system, before the server acts on it or hands it to
// the [Handler].
//
// The Authorizer is a decision point for every ASDU addressed to the
// station (its common address or the global address 255): time
// synchronization (ASDU 6, addressed or broadcast; a refused one is not
// applied), general interrogation (ASDU 7), general commands (ASDU 20),
// generic services (ASDUs 10 and 21), the disturbance orders (ASDUs 24
// and 25, whether the server runs the transfer from a
// [DisturbanceSource] or the Handler does) and private ASDUs. It is
// supplemental: it runs after the address check, and an ASDU to another
// common address is dropped without asking it; without it every ASDU is
// acted on. Not asked: the link procedures of IEC 60870-5-103 clause 6
// (reset of the communication unit and of the FCB, which also send the
// identification, the request of link status, the polls of class 1 and 2
// data), which the station answers to whoever asks on the line, and an
// ASDU that does not decode.
//
// It runs on the goroutine that calls the Handler; while it runs, later
// requests wait in the input (DFC is set while it is more than half full)
// and the link layer goes on answering the polls. ctx has no deadline and
// is cancelled when the server is closed or stops; a decision that
// returns nil after that has refused ([iec103.ErrDecisionEnded]) and
// nothing is done. A decision that blocks holds the next requests until
// it returns or the server stops.
// The server sets no deadline of its own: how long a decision may take is
// the application's to say. Bound it inside the decision with
// context.WithTimeout on ctx, and refuse when that ends.
//
// A decision grants one ASDU. A non-nil error refuses, answered as the
// standard answers a request the equipment does not carry out: a general
// command with a negative acknowledgement (cause 21, clause 7.4.4), a
// generic write command (ASDU 10, cause 40) with cause 41 and a generic
// read command (ASDU 21, cause 42) with cause 43, each an ASDU 10 without
// data sets (clause 7.4.8; that it carries none is an interpretation);
// every other ASDU, for which clause 7 defines no negative answer, is not
// answered. A [Refusal] with Silent set answers nothing; the error text is
// never sent. A decision that panics refuses the ASDU and the station
// goes on; one that ends its goroutine (runtime.Goexit) stops the station
// with [iec103.ErrCallbackExited]. One that calls [Server.Close] has
// refused.
//
// The request is a description: ASDU is a copy, decoded anew, and
// changing it changes nothing the station does. On a serial line the
// controlling system has no identity beyond the link address the
// configuration names.
type Request struct {
	// Seq is the number of the ASDU since the server started, from 1,
	// counting every decoded ASDU.
	Seq uint64
	// ASDU is the request.
	ASDU *iec103.ASDU
	// Broadcast reports a send/no reply to the broadcast address.
	Broadcast bool
}

// Refusal is an error an Authorizer returns to refuse a request without
// any answer. Any other non-nil error refuses with the answer [Request]
// describes.
type Refusal struct {
	// Silent sends no answer: the request is discarded.
	Silent bool
}

// Error describes the refusal.
func (r *Refusal) Error() string {
	if r.Silent {
		return "iec103: request refused, not answered"
	}
	return "iec103: request refused"
}

// Outcome is what became of an ASDU the controlling system sent. Each
// names the stage it reports and no later one: an ASDU allowed or passed
// is acted on or handed to the Handler, which may still refuse it;
// nothing here says that an answer was transmitted.
type Outcome uint8

// The outcomes of a received ASDU.
const (
	// OutcomeUndecodable: the ASDU did not decode and was dropped; Err
	// says why and the other fields are zero.
	OutcomeUndecodable Outcome = iota + 1
	// OutcomeOtherCommonAddr: the ASDU is for another common address and
	// was dropped without asking the Authorizer.
	OutcomeOtherCommonAddr
	// OutcomePassed: no Authorizer is set; it is acted on.
	OutcomePassed
	// OutcomeAllowed: the Authorizer returned nil; it is acted on.
	OutcomeAllowed
	// OutcomeRefused: the Authorizer returned Err; it was answered as
	// [Request] says, or discarded.
	OutcomeRefused
	// OutcomeFailed: the Authorizer panicked (refused) or ended its
	// goroutine (the station stops).
	OutcomeFailed
	// OutcomeEnded: the Authorizer returned nil after the station stopped;
	// Err is [iec103.ErrDecisionEnded] and nothing was done.
	OutcomeEnded
)

// String returns the name of the outcome.
func (o Outcome) String() string {
	switch o {
	case OutcomeUndecodable:
		return "undecodable"
	case OutcomeOtherCommonAddr:
		return "other common address"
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
// OnRequest is called synchronously: for an undecodable ASDU on the link's
// reader, which delays the answers of the link layer, and otherwise on the
// goroutine that calls the Handler, before it. It must return at once. One
// that panics is logged and changes nothing; the values are copies.
type RequestEvent struct {
	// Seq is [Request.Seq], zero for an undecodable ASDU. It keys one
	// request and is not a metric label.
	Seq uint64
	// Type, Cause, CommonAddr, Fun and Inf describe the ASDU; Broadcast
	// is [Request.Broadcast].
	Type       iec103.TypeID
	Cause      iec103.Cause
	CommonAddr uint8
	Fun        iec103.FunctionType
	Inf        iec103.InfoNumber
	Broadcast  bool
	Outcome    Outcome
	// Err is the decoding error, the Authorizer's error, or why the
	// decision failed or ended.
	Err error
}

var errAuthorizerPanicked = errors.New("iec103: authorizer did not return normally")

func (s *Server) observe(seq uint64, m *inbound, out Outcome, err error) {
	f := s.cfg.OnRequest
	if f == nil {
		return
	}
	ev := RequestEvent{Seq: seq, Outcome: out, Err: err}
	if m != nil {
		a := m.a
		ev.Type, ev.Cause, ev.CommonAddr, ev.Fun, ev.Inf = a.Type, a.Cause, a.CommonAddr, a.Fun, a.Inf
		ev.Broadcast = m.broadcast
	}
	_ = s.running.Call(s.log, "OnRequest", func() { f(ev) })
}

// decide reports whether the server may act on m.
func (s *Server) decide(seq uint64, m *inbound) bool {
	if ca := m.a.CommonAddr; ca != s.ca && ca != iec103.CommonAddrGlobal {
		s.observe(seq, m, OutcomeOtherCommonAddr, nil)
		return false
	}
	f := s.cfg.Authorizer
	if f == nil {
		if s.cfg.OnRequest != nil {
			s.observe(seq, m, OutcomePassed, nil)
		}
		return true
	}
	return s.authorize(f, seq, m)
}

// authorize asks the Authorizer about m and answers a refusal.
func (s *Server) authorize(f func(context.Context, Request) error, seq uint64, m *inbound) bool {
	cp, err := iec103.DecodeIn(bytes.Clone(m.raw), s.cfg.Location)
	if err != nil { // decoded once already
		cp = m.a
	}
	req := Request{Seq: seq, ASDU: cp, Broadcast: m.broadcast}
	var derr error
	normal := false
	defer func() {
		if !normal {
			s.observe(seq, m, OutcomeFailed, iec103.ErrCallbackExited)
		}
	}()
	cerr := s.running.Call(s.log, "Authorizer", func() { derr = f(s.ctx, req) })
	normal = true
	switch {
	case cerr != nil:
		s.log.Security().Warn("request refused: the authorizer did not return normally", "asdu", m.a.String())
		s.observe(seq, m, OutcomeFailed, errAuthorizerPanicked)
		s.refuse(m.a, nil)
		return false
	case s.ctx.Err() != nil:
		s.observe(seq, m, OutcomeEnded, iec103.ErrDecisionEnded)
		return false
	case derr != nil:
		s.log.Security().Info("request refused by the authorizer", "asdu", m.a.String(), "error", derr)
		s.observe(seq, m, OutcomeRefused, derr)
		s.refuse(m.a, derr)
		return false
	}
	s.observe(seq, m, OutcomeAllowed, nil)
	return true
}

// refuse answers a refused request as [Request] describes.
func (s *Server) refuse(a *iec103.ASDU, err error) {
	// The error is the Authorizer's: its methods are application code.
	if r, ok := callback.As[*Refusal](s.log, "Authorizer error", err); ok && r.Silent {
		return
	}
	switch a.Body.(type) {
	case iec103.GeneralCommand:
		_ = s.ack(a, false)
	case iec103.GenericData:
		if a.Cause == iec103.CauseGenericWrite {
			_ = s.GenericAnswer(a, iec103.CauseGenericWriteNack)
		}
	case iec103.GenericCommand:
		if a.Cause == iec103.CauseGenericRead {
			_ = s.GenericAnswer(a, iec103.CauseGenericReadInvalid)
		}
	default:
	}
}
