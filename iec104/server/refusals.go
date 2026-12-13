// SPDX-License-Identifier: MIT

package server

import (
	"fmt"

	"github.com/otfabric/go-iec60870-5/internal/callback"
)

// The connections closed at the admission bound are reported on two lanes,
// so that ordinary traffic cannot hold the security facts (OBS-R03 of
// otfabric/engineering policy 1.11; OBSERVABILITY.md, "Security-event
// capacity"):
//
//   - the report lane, a goroutine that calls Observer.Connection with one
//     ConnectionRejected per reason for as many connections as were closed
//     since its last call. It never calls the Logger: a call of the
//     observer that does not return normally, or that ends the goroutine,
//     is handed to the log lane.
//   - the log lane, a goroutine that writes the "connections rejected"
//     entries, with counts of its own, and the failures of the report lane.
//
// Each lane counts instead of queueing: what comes while it delivers is
// added to its counts, so memory stays the same under any flood, and
// nothing is dropped. A Logger that blocks holds only the log lane, and an
// observer that blocks only the report lane; neither holds the accept loop,
// which only counts (admit). Neither lane holds the close while it runs
// application code (Holding.Outside): a lane that is still in the
// application's code when Close returns delivers what was counted before
// the close once it returns, and then ends.

// refusals counts the connections closed at the admission bound since the
// last delivery of a lane, by reason.
type refusals struct {
	pending  int // WithMaxPendingConnections: RejectAdmissionLimit
	address  int // WithMaxPendingPerAddress: RejectAddressLimit
	sessions int // WithMaxSessions: RejectSessionLimit
}

func (r refusals) any() bool { return r.pending > 0 || r.address > 0 || r.sessions > 0 }

func (r *refusals) add(reason RejectReason, n int) {
	switch reason {
	case RejectAdmissionLimit:
		r.pending += n
	case RejectAddressLimit:
		r.address += n
	case RejectSessionLimit:
		r.sessions += n
	default:
		// Not a reason of the admission bound.
	}
}

// refusal is one report of a lane: n connections closed for reason.
type refusal struct {
	reason RejectReason
	n      int
}

// list returns the reports of r, in the order of the bounds.
func (r refusals) list() []refusal {
	var out []refusal
	for _, x := range []refusal{{RejectAdmissionLimit, r.pending}, {RejectAddressLimit, r.address},
		{RejectSessionLimit, r.sessions}} {
		if x.n > 0 {
			out = append(out, x)
		}
	}
	return out
}

// refuseLocked counts a connection closed at the admission bound for
// reason on both lanes and starts the goroutine of a lane that has none.
// s.mu is held; admit, on the accept loop, calls it, which runs no
// application code and waits for nothing here.
func (s *Server) refuseLocked(reason RejectReason) {
	if s.opts.observer.Connection != nil {
		s.toReport.add(reason, 1)
		if !s.reporting && s.tail.Hold() {
			s.reporting = true
			go s.reportRefused()
		}
	}
	s.toLog.add(reason, 1)
	s.startLogLaneLocked()
}

// startLogLaneLocked starts the goroutine of the log lane unless it runs;
// s.mu is held.
func (s *Server) startLogLaneLocked() {
	if !s.logging && s.tail.Hold() {
		s.logging = true
		go s.logRefused()
	}
}

// rejectedEvent is the ConnectionRejected of n connections closed for
// reason, with admitting connections in admission and open sessions.
func (s *Server) rejectedEvent(x refusal, admitting, open int) ConnectionEvent {
	var err error
	switch x.reason {
	case RejectAddressLimit:
		err = fmt.Errorf("%w: %d connections closed (limit %d per address)",
			errAddressLimit, x.n, s.opts.maxPerAddr)
	case RejectSessionLimit:
		err = fmt.Errorf("%w: %d connections closed (%d sessions, %d pending; limit %d)",
			errSessionLimit, x.n, open, admitting, s.opts.maxSessions)
	default:
		err = fmt.Errorf("%w: %d connections closed (%d pending; limit %d)",
			errAdmissionLimit, x.n, admitting, s.opts.maxPending)
	}
	return ConnectionEvent{Kind: ConnectionRejected, Reason: x.reason, Err: err}
}

// reportRefused is the report lane: it calls Observer.Connection for the
// connections counted in toReport until there are none.
func (s *Server) reportRefused() {
	h := s.tail.Holding() // taken by refuseLocked; let go of around the observer
	var rest []refusal    // the reports taken and not yet delivered
	normal := false
	defer func() {
		if !normal {
			s.reportLaneExited(rest)
		}
	}()
	defer h.Release()
	defer s.enter()()
	f := s.opts.observer.Connection
	for {
		s.mu.Lock()
		rest = s.toReport.list()
		s.toReport = refusals{}
		if len(rest) == 0 {
			s.reporting = false
			s.mu.Unlock()
			normal = true
			return
		}
		admitting, open := len(s.admitting), len(s.sessions)
		s.mu.Unlock()
		for len(rest) > 0 {
			ev := s.rejectedEvent(rest[0], admitting, open)
			rest = rest[1:] // delivered once the observer has it, also when it fails
			var fail *callback.Failure
			h.Outside(func() { fail = s.running.Contain("Observer.Connection", func() { f(ev) }) })
			if fail != nil {
				s.mu.Lock()
				s.reportFailed++
				s.lastFailure = fail
				s.startLogLaneLocked()
				s.mu.Unlock()
			}
		}
	}
}

// reportLaneExited runs when Observer.Connection ended the goroutine of
// the report lane (runtime.Goexit): the reports it had taken and not
// delivered are counted again, a new goroutine delivers them and those
// counted since, and the log lane logs the exit.
func (s *Server) reportLaneExited(rest []refusal) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, x := range rest {
		s.toReport.add(x.reason, x.n)
	}
	s.reporting = false
	if s.toReport.any() && s.tail.Hold() {
		s.reporting = true
		go s.reportRefused()
	}
	s.reportExited++
	s.startLogLaneLocked()
}

// logRefused is the log lane: it writes the entries of the connections
// counted in toLog, and of the failures of the report lane, until there
// are none.
func (s *Server) logRefused() {
	h := s.tail.Holding() // taken by startLogLaneLocked; let go of around the Logger
	normal := false
	defer func() {
		if !normal {
			s.logLaneExited()
		}
	}()
	defer h.Release()
	defer s.enter()()
	for {
		s.mu.Lock()
		r := s.toLog
		s.toLog = refusals{}
		failed, fail, exited := s.reportFailed, s.lastFailure, s.reportExited
		s.reportFailed, s.lastFailure, s.reportExited = 0, nil, 0
		if !r.any() && failed == 0 && exited == 0 {
			s.logging = false
			s.mu.Unlock()
			normal = true
			return
		}
		s.mu.Unlock()
		h.Outside(func() {
			if r.pending > 0 {
				s.log.Warn("connections rejected", "reason", "admission limit reached", "count", r.pending,
					"limit", s.opts.maxPending)
			}
			if r.address > 0 {
				s.log.Warn("connections rejected", "reason", "address admission limit reached", "count", r.address,
					"limit", s.opts.maxPerAddr)
			}
			if r.sessions > 0 {
				s.log.Warn("connections rejected", "reason", "session limit reached", "count", r.sessions,
					"limit", s.opts.maxSessions)
			}
			if failed > 0 {
				s.log.Error("callback did not return normally", "callback", fail.Name, "value", fail.Value,
					"stack", fail.Stack, "count", failed)
			}
			if exited > 0 {
				s.log.Error("callback ended its goroutine", "callback", "Observer.Connection", "count", exited)
			}
		})
	}
}

// logLaneExited runs when the Logger ended the goroutine of the log lane
// (runtime.Goexit). The entries it was writing are lost; a new goroutine
// writes those counted since.
func (s *Server) logLaneExited() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.logging = false
	if s.toLog.any() || s.reportFailed > 0 || s.reportExited > 0 {
		s.startLogLaneLocked()
	}
}
