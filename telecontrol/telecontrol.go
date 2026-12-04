// SPDX-License-Identifier: MIT

// Package telecontrol holds the application procedures that
// IEC 60870-5-101 and IEC 60870-5-104 share (IEC 60870-5-5 as profiled by
// the two companion standards): how a controlling station recognises the
// answers to its requests, and how it runs the request kinds that are
// answered with a confirmation (commands, clock synchronization), with
// data and a termination (interrogation, counter interrogation) or with
// the data itself (read).
//
// Neither companion standard has a transaction identifier: answers are
// recognised by type identification, common address, information object
// address and cause of transmission. A [Requester] keeps the outstanding
// requests and routes each received ASDU to the request it answers.
//
// A confirmation is accepted only for the exchange it answers: two
// requests whose answers could not be told apart ([Conflicting]: the same
// type identification and information object address, for the same
// station or for a station and the broadcast address) are not
// outstanding at the same time, the second returns [ErrBusy]. A request
// that ended without its answer (at its deadline, say) stays registered
// as an ended exchange until that answer arrives, the link is lost and
// the Requester's requests are failed ([Requester.FailAll]), or
// [Requester.AbandonTimeout] passes: an answer that arrives after its
// request ended is not taken by a later request. It goes to the
// application and is counted ([Requester.StaleDropped]), and a new
// request it could answer returns an error wrapping both [ErrBusy] and
// [ErrPending] until the ended exchange is released. An answer that
// arrives after the abandon timeout cannot be told from the answer to a
// later identical request.
//
// The package is transport independent: the companion standard packages
// supply a send function and feed received ASDUs to [Requester.Dispatch].
package telecontrol

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"
)

// ErrBusy reports a request that cannot be issued because an identical one
// is still awaiting its answer: the answers could not be told apart.
var ErrBusy = errors.New("telecontrol: identical request pending")

// ErrPending reports a request that cannot be issued yet because a request
// whose answers could not be told apart from its own ended without its
// answer and is still waiting for it, or because [MaxAbandoned] ended
// requests are waiting. The error that reports it wraps [ErrBusy] as well.
var ErrPending = errors.New("telecontrol: an ended identical request is still awaiting its answer")

// MaxAbandoned bounds the ended requests a [Requester] keeps registered
// until their answers arrive: while that many are registered, every new
// request returns an error wrapping [ErrBusy] and [ErrPending].
const MaxAbandoned = 64

// DefaultAbandonTimeout is how long an ended request stays registered for
// its answer when neither [Requester.AbandonTimeout] nor
// [Requester.Timeout] is set.
const DefaultAbandonTimeout = 30 * time.Second

// ErrResultLimit reports a collecting request ([Requester.Collect]) whose
// station sent more ASDUs than [Requester.MaxResult] allows: the request
// ends there, with the ASDUs collected so far.
var ErrResultLimit = errors.New("telecontrol: result limit reached")

// NegativeError reports that the controlled station answered a request
// with a negative confirmation or with one of the "unknown ..." causes of
// transmission.
type NegativeError struct {
	// ASDU is the answer of the controlled station.
	ASDU *asdu.ASDU
}

// Error describes the rejection.
func (e *NegativeError) Error() string {
	if e.ASDU == nil {
		return "telecontrol: negative confirmation"
	}
	return fmt.Sprintf("telecontrol: %s rejected by station %d: %s", e.ASDU.Type, e.ASDU.CommonAddr, e.ASDU.Cause)
}

// Cause returns the cause of transmission of the rejection.
func (e *NegativeError) Cause() asdu.Cause {
	if e.ASDU == nil {
		return 0
	}
	return e.ASDU.Cause
}

// Rejected returns a [*NegativeError] for a mirror that refuses its
// request, or nil.
func Rejected(a *asdu.ASDU) error {
	if a.Negative || a.Cause.IsUnknown() {
		return &NegativeError{ASDU: a}
	}
	return nil
}

// Confirmation returns the cause of the positive or negative confirmation
// of req: deactivation confirmation for a deactivation, activation
// confirmation otherwise.
func Confirmation(req *asdu.ASDU) asdu.Cause {
	if req.Cause == asdu.CauseDeactivation {
		return asdu.CauseDeactivationCon
	}
	return asdu.CauseActivationCon
}

// Mirrored reports whether a is the controlled station's mirror of req: a
// confirmation, termination or rejection. p tells the broadcast common
// address.
func Mirrored(p asdu.Params, req, a *asdu.ASDU) bool {
	if a.Type != req.Type {
		return false
	}
	if a.CommonAddr != req.CommonAddr && !p.IsBroadcast(req.CommonAddr) {
		return false
	}
	switch a.Cause {
	case asdu.CauseActivationCon, asdu.CauseActivationTerm:
		if req.Cause == asdu.CauseDeactivation {
			return false
		}
	case asdu.CauseDeactivationCon:
		if req.Cause != asdu.CauseDeactivation {
			return false
		}
	case asdu.CauseUnknownType, asdu.CauseUnknownCause, asdu.CauseUnknownCommonAddr, asdu.CauseUnknownIOA,
		asdu.CauseNotAuthorized:
	default:
		return false
	}
	f, r := a.First(), req.First()
	return f != nil && r != nil && f.Address() == r.Address()
}

// FromStation reports whether a is monitor-direction data from the
// station (or stations) req addressed. Parameters of measured values
// (P_ME_NA_1..P_ME_NC_1) are control-direction types a station also
// reports in answer to an interrogation.
func FromStation(p asdu.Params, req, a *asdu.ASDU) bool {
	if a.Type.InControlDirection() && !interrogatedParameter(a) {
		return false
	}
	return a.CommonAddr == req.CommonAddr || p.IsBroadcast(req.CommonAddr)
}

func interrogatedParameter(a *asdu.ASDU) bool {
	return a.Type >= asdu.P_ME_NA_1 && a.Type <= asdu.P_ME_NC_1 &&
		a.Cause >= asdu.CauseInterrogatedStation && a.Cause <= asdu.CauseInterrogatedGroup16
}

func processData(p asdu.Params, req, a *asdu.ASDU) bool {
	return !a.Type.IsFileTransfer() && FromStation(p, req, a)
}

// Conflicting reports whether the answers to requests a and b could not
// be told apart: they have the same type identification and address of
// the first information object, and the same common address or one of
// them is the broadcast address of p, whose mirrors may carry any.
func Conflicting(p asdu.Params, a, b *asdu.ASDU) bool {
	fa, fb := a.First(), b.First()
	if a.Type != b.Type || fa == nil || fb == nil || fa.Address() != fb.Address() {
		return false
	}
	return a.CommonAddr == b.CommonAddr || p.IsBroadcast(a.CommonAddr) || p.IsBroadcast(b.CommonAddr)
}

type exchange struct {
	req   *asdu.ASDU
	match func(a *asdu.ASDU) bool
	// done reports whether a, delivered to the exchange, is the answer
	// that ends it. Dispatch hands nothing to an exchange that ended, so
	// what arrives after the answer (the activation termination after the
	// confirmation of a command) reaches the application even while the
	// waiting request has not unregistered yet. Dispatch calls it with the
	// Requester's lock held, in arrival order.
	done  func(a *asdu.ASDU) bool
	ended bool
	// failed is set when FailAll ended the exchange: no answer follows.
	failed bool
	// abandoned is set when the request ended without its answer: the
	// exchange stays registered, taking its own answers from everyone
	// else, until the answer that ends it arrives, FailAll, or timer.
	abandoned bool
	timer     *time.Timer
	// limit, when positive, bounds the ASDUs queued for the request: an
	// ASDU beyond it is not queued, and the request ends with overflow
	// once it has taken what is queued.
	limit    int
	overflow error

	mu    sync.Mutex
	items []*asdu.ASDU
	err   error
	sig   chan struct{}
}

// queueMargin is what a collecting request queues beyond MaxResult: the
// confirmation, the termination and the mirrors of an earlier request
// that may arrive while the request is still being sent.
const queueMargin = 8

func (x *exchange) deliver(a *asdu.ASDU) {
	x.mu.Lock()
	if x.limit > 0 && len(x.items) >= x.limit {
		if x.err == nil {
			x.err = x.overflow
		}
	} else {
		x.items = append(x.items, a)
	}
	x.mu.Unlock()
	x.signal()
}

func (x *exchange) fail(err error) {
	x.mu.Lock()
	if x.err == nil {
		x.err = err
	}
	x.mu.Unlock()
	x.signal()
}

func (x *exchange) signal() {
	select {
	case x.sig <- struct{}{}:
	default:
	}
}

func (x *exchange) next(ctx context.Context) (*asdu.ASDU, error) {
	for {
		x.mu.Lock()
		if len(x.items) > 0 {
			a := x.items[0]
			x.items = x.items[1:]
			x.mu.Unlock()
			return a, nil
		}
		err := x.err
		x.mu.Unlock()
		if err != nil {
			return nil, err
		}
		select {
		case <-x.sig:
		case <-ctx.Done():
			return nil, fmt.Errorf("telecontrol: waiting for answer to %s: %w", x.req.Type, ctx.Err())
		}
	}
}

// Requester runs requests of a controlling station. Its methods are safe
// for concurrent use.
type Requester struct {
	// Params are the ASDU parameters (for the broadcast address).
	Params asdu.Params
	// Send transmits a request. It is called without locks held. A
	// request whose Send fails is forgotten, unless the error wraps
	// ctx's error: a transport that returns at the deadline may still
	// deliver it, so it is kept as a request that ended without its
	// answer.
	Send func(ctx context.Context, a *asdu.ASDU) error
	// Timeout bounds every request whose context has no earlier deadline.
	// Zero means no bound beyond the context.
	Timeout time.Duration
	// MaxResult bounds the ASDUs one collecting request returns: the one
	// that would exceed it ends the request with [ErrResultLimit]. Zero
	// means no bound beyond the context.
	MaxResult int
	// AbandonTimeout bounds how long a request that ended without its
	// answer stays registered for it. Zero or negative means Timeout, or
	// [DefaultAbandonTimeout] when Timeout is not set.
	AbandonTimeout time.Duration

	mu        sync.Mutex
	exchanges []*exchange
	abandoned int // exchanges in exchanges that are abandoned
	testSeq   uint16

	staleDropped  atomic.Uint64
	staleTimeouts atomic.Uint64
}

// StaleDropped returns how many received ASDUs answered a request that
// had already ended without its answer. They were taken by no other
// request; Dispatch reported them as not consumed, for the application.
func (r *Requester) StaleDropped() uint64 { return r.staleDropped.Load() }

// StaleTimeouts returns how many requests that ended without their answer
// were released because the answer did not arrive within the abandon
// timeout ([Requester.AbandonTimeout]).
func (r *Requester) StaleTimeouts() uint64 { return r.staleTimeouts.Load() }

func (r *Requester) abandonTimeout() time.Duration {
	switch {
	case r.AbandonTimeout > 0:
		return r.AbandonTimeout
	case r.Timeout > 0:
		return r.Timeout
	}
	return DefaultAbandonTimeout
}

// Dispatch hands a received ASDU to the requests it answers and reports
// whether one consumed it as a mirror (a confirmation, termination or
// rejection). Process data that answers an interrogation or read is
// delivered to the request and reported as not consumed, so the caller
// passes it on to the application as well. An ASDU that answers a request
// that ended without its answer is handed to no request, counted
// ([Requester.StaleDropped]) and reported as not consumed; the answer that
// ends that request releases it.
func (r *Requester) Dispatch(a *asdu.ASDU) (consumed bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, x := range r.exchanges {
		if x.abandoned && (Mirrored(r.Params, x.req, a) || (x.match != nil && x.match(a))) {
			r.staleDropped.Add(1)
			if x.done != nil && x.done(a) {
				r.remove(x)
			}
			return false
		}
	}
	for _, x := range r.exchanges {
		switch {
		case x.ended || x.abandoned:
			continue
		case Mirrored(r.Params, x.req, a):
			consumed = true
		case x.match != nil && x.match(a):
		default:
			continue
		}
		x.deliver(a)
		x.ended = x.done != nil && x.done(a)
	}
	return consumed
}

// FailAll ends every outstanding request with err, for example when the
// link is lost, and releases the requests that ended without their
// answer: none is expected any more.
func (r *Requester) FailAll(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, x := range append([]*exchange(nil), r.exchanges...) {
		if x.abandoned {
			r.remove(x)
			continue
		}
		x.failed = true
		x.fail(err)
	}
}

func (r *Requester) begin(ctx context.Context, req *asdu.ASDU, also, done func(*asdu.ASDU) bool) (*exchange, error) {
	return r.beginLimited(ctx, req, also, done, 0, nil)
}

// beginLimited is begin for an exchange that queues at most limit ASDUs
// (no bound when limit is not positive) and then ends with overflow.
func (r *Requester) beginLimited(ctx context.Context, req *asdu.ASDU, also, done func(*asdu.ASDU) bool,
	limit int, overflow error) (*exchange, error) {
	if req.First() == nil {
		return nil, fmt.Errorf("%w: request without information object", asdu.ErrInvalidValue)
	}
	x := &exchange{req: req, match: also, done: done, limit: limit, overflow: overflow, sig: make(chan struct{}, 1)}
	r.mu.Lock()
	if r.abandoned >= MaxAbandoned {
		r.mu.Unlock()
		return nil, fmt.Errorf("%w: %w: %d ended requests await their answers", ErrBusy, ErrPending, r.abandoned)
	}
	for _, o := range r.exchanges {
		switch {
		case !Conflicting(r.Params, o.req, req):
		case o.abandoned:
			r.mu.Unlock()
			return nil, fmt.Errorf("%w: %w: %s to %d", ErrBusy, ErrPending, req.Type, req.CommonAddr)
		default:
			r.mu.Unlock()
			return nil, fmt.Errorf("%w: %s to %d", ErrBusy, req.Type, req.CommonAddr)
		}
	}
	r.exchanges = append(r.exchanges, x)
	r.mu.Unlock()
	if err := r.Send(ctx, req); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			// The transport may have taken req and still deliver it.
			r.end(x)
		} else {
			r.mu.Lock()
			r.remove(x)
			r.mu.Unlock()
		}
		return nil, err
	}
	return x, nil
}

// confirming ends an exchange that waits for the confirmation: any answer
// but an activation termination, which concludes an earlier request for
// the same object.
func confirming(a *asdu.ASDU) bool { return a.Cause != asdu.CauseActivationTerm }

// end unregisters the exchange of a request that returned. One that ended
// without its answer, and not because FailAll ended it, stays registered
// as abandoned until that answer, FailAll or the abandon timeout releases
// it.
func (r *Requester) end(x *exchange) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if x.ended || x.failed {
		r.remove(x)
		return
	}
	x.abandoned = true
	r.abandoned++
	x.timer = time.AfterFunc(r.abandonTimeout(), func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.remove(x) {
			r.staleTimeouts.Add(1)
		}
	})
}

// remove unregisters x and reports whether it was registered. The caller
// holds r.mu.
func (r *Requester) remove(x *exchange) bool {
	for i, o := range r.exchanges {
		if o == x {
			r.exchanges = append(r.exchanges[:i], r.exchanges[i+1:]...)
			if x.abandoned {
				r.abandoned--
				x.timer.Stop()
			}
			return true
		}
	}
	return false
}

func (r *Requester) bound(ctx context.Context) (context.Context, context.CancelFunc) {
	if r.Timeout <= 0 {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, r.Timeout)
}

// Confirmed sends req and waits for its confirmation. A negative
// confirmation or an "unknown ..." answer is returned as a
// [*NegativeError]. An activation termination that arrives first
// concludes an earlier request for the same object and is skipped.
func (r *Requester) Confirmed(ctx context.Context, req *asdu.ASDU) error {
	ctx, cancel := r.bound(ctx)
	defer cancel()
	x, err := r.begin(ctx, req, nil, confirming)
	if err != nil {
		return err
	}
	defer r.end(x)
	for {
		a, err := x.next(ctx)
		if err != nil {
			return err
		}
		if a.Cause == asdu.CauseActivationTerm {
			continue
		}
		return Rejected(a)
	}
}

// Collect sends req and collects the process data the station sends with
// cause until the activation termination of req arrives. On error the
// data collected so far is returned with it. An ASDU beyond MaxResult ends
// the request with [ErrResultLimit].
func (r *Requester) Collect(ctx context.Context, req *asdu.ASDU, cause asdu.Cause) ([]*asdu.ASDU, error) {
	ctx, cancel := r.bound(ctx)
	defer cancel()
	ended := false // the exchange's view, under the Requester's lock
	limit, overflow := 0, error(nil)
	if r.MaxResult > 0 {
		// While Send is blocked nothing is taken from the queue: it holds
		// no more than the answer that ends the request at the bound.
		limit = r.MaxResult + queueMargin
		overflow = fmt.Errorf("%w: more than %d ASDUs answer %s", ErrResultLimit, r.MaxResult, req.Type)
	}
	x, err := r.beginLimited(ctx, req, func(a *asdu.ASDU) bool {
		return a.Cause == cause && processData(r.Params, req, a)
	}, func(a *asdu.ASDU) bool {
		switch {
		case a.Type != req.Type:
			return false
		case Rejected(a) != nil:
			return true
		case a.Cause != asdu.CauseActivationTerm:
			ended = true // confirmed: the next termination ends it
			return false
		}
		return ended
	}, limit, overflow)
	if err != nil {
		return nil, err
	}
	defer r.end(x)
	var data []*asdu.ASDU
	confirmed := false
	for {
		a, err := x.next(ctx)
		if err != nil {
			return data, err
		}
		if a.Type != req.Type {
			if r.MaxResult > 0 && len(data) >= r.MaxResult {
				return data, fmt.Errorf("%w: more than %d ASDUs answer %s", ErrResultLimit, r.MaxResult, req.Type)
			}
			data = append(data, a)
			continue
		}
		if err := Rejected(a); err != nil {
			return data, err
		}
		switch {
		case a.Cause != asdu.CauseActivationTerm:
			confirmed = true
		case confirmed:
			return data, nil
		}
	}
}

// Read sends a read command (C_RD_NA_1) for ioa and returns the ASDU the
// station answers with cause "request" for that address.
func (r *Requester) Read(ctx context.Context, ca asdu.CommonAddr, ioa asdu.IOA) (*asdu.ASDU, error) {
	ctx, cancel := r.bound(ctx)
	defer cancel()
	req := asdu.New(asdu.CauseRequest, ca, asdu.Read{IOA: ioa})
	x, err := r.begin(ctx, req, func(a *asdu.ASDU) bool {
		if a.Cause != asdu.CauseRequest || !processData(r.Params, req, a) {
			return false
		}
		for _, o := range a.Objects {
			if o.Address() == ioa {
				return true
			}
		}
		return false
	}, func(a *asdu.ASDU) bool { return a.Type != req.Type || Rejected(a) != nil })
	if err != nil {
		return nil, err
	}
	defer r.end(x)
	for {
		a, err := x.next(ctx)
		if err != nil {
			return nil, err
		}
		if a.Type != req.Type {
			return a, nil
		}
		if err := Rejected(a); err != nil {
			return nil, err
		}
	}
}

// Interrogate runs an interrogation (C_IC_NA_1) with qualifier qoi.
func (r *Requester) Interrogate(ctx context.Context, ca asdu.CommonAddr, qoi asdu.QOI) ([]*asdu.ASDU, error) {
	return r.Collect(ctx, asdu.New(asdu.CauseActivation, ca, asdu.Interrogation{Qualifier: qoi}), qoi.Cause())
}

// CounterInterrogate runs a counter interrogation (C_CI_NA_1).
//
// With freeze [asdu.FreezeRead] it is a counter request: the station
// confirms, sends the integrated totals and terminates, and the totals are
// returned. With a freeze or reset qualifier it is a counter freeze
// command: the station only confirms it and sends no readings
// (IEC 60870-5-101:2003 7.4.8, mode C/D, figures 95 and 96), so the call
// returns at the confirmation with no data; collect the frozen values with
// a following request.
func (r *Requester) CounterInterrogate(ctx context.Context, ca asdu.CommonAddr, request, freeze uint8) ([]*asdu.ASDU, error) {
	obj := asdu.CounterInterrogation{Request: request, Freeze: freeze}
	req := asdu.New(asdu.CauseActivation, ca, obj)
	if freeze != asdu.FreezeRead {
		return nil, r.Confirmed(ctx, req)
	}
	return r.Collect(ctx, req, obj.Cause())
}

// Command sends a process command with cause activation (or deactivation
// when deactivate is set) and waits for its confirmation.
func (r *Requester) Command(ctx context.Context, ca asdu.CommonAddr, obj asdu.InformationObject, deactivate bool) error {
	if obj == nil {
		return fmt.Errorf("%w: nil command", asdu.ErrInvalidValue)
	}
	cause := asdu.CauseActivation
	if deactivate {
		cause = asdu.CauseDeactivation
	}
	req := asdu.New(cause, ca, obj)
	if !req.Type.IsProcessCommand() {
		return fmt.Errorf("%w: %T is not a process command", asdu.ErrTypeMismatch, obj)
	}
	return r.Confirmed(ctx, req)
}

// Parameter loads a parameter of measured value (P_ME_NA_1, P_ME_NB_1,
// P_ME_NC_1) or sends a parameter activation (P_AC_NA_1) with cause
// activation and waits for its confirmation (IEC 60870-5-101:2003 7.4.9,
// parameter loading; 7.4.10, parameter activation).
func (r *Requester) Parameter(ctx context.Context, ca asdu.CommonAddr, obj asdu.InformationObject) error {
	if obj == nil {
		return fmt.Errorf("%w: nil parameter", asdu.ErrInvalidValue)
	}
	req := asdu.New(asdu.CauseActivation, ca, obj)
	if !req.Type.IsParameter() {
		return fmt.Errorf("%w: %T is not a parameter", asdu.ErrTypeMismatch, obj)
	}
	return r.Confirmed(ctx, req)
}

// ClockSync sends a clock synchronization command (C_CS_NA_1).
func (r *Requester) ClockSync(ctx context.Context, ca asdu.CommonAddr, t time.Time) error {
	return r.Confirmed(ctx, asdu.New(asdu.CauseActivation, ca, asdu.ClockSync{Time: asdu.At(t)}))
}

// TestCommand sends a test command. With withTime set it is C_TS_TA_1
// with the test sequence counter, starting at 0 and incremented per
// command (IEC 60870-5-104 8.8), and the current time (the only test
// command of IEC 60870-5-104); otherwise C_TS_NA_1 with the fixed test bit
// pattern (IEC 60870-5-101).
func (r *Requester) TestCommand(ctx context.Context, ca asdu.CommonAddr, withTime bool) error {
	obj := asdu.TestCommand{Counter: asdu.TestPattern}
	if withTime {
		r.mu.Lock()
		obj = asdu.TestCommand{Counter: r.testSeq, Time: asdu.Now()}
		r.testSeq++
		r.mu.Unlock()
	}
	return r.Confirmed(ctx, asdu.New(asdu.CauseActivation, ca, obj))
}

// SetDelay sends the transmission delay d to the station: C_CD_NA_1 with
// cause spontaneous ("set delay", IEC 60870-5-101:2003 7.3.4.7 and
// 7.4.12). The station corrects the time of every following clock
// synchronization command by it. No application answer is defined; the
// call returns when the link layer delivered the command. d is sent in
// milliseconds, 0..59999.
func (r *Requester) SetDelay(ctx context.Context, ca asdu.CommonAddr, d time.Duration) error {
	ms := min(max(d.Milliseconds(), 0), 59999)
	return r.Send(ctx, asdu.New(asdu.CauseSpontaneous, ca, asdu.DelayAcquisition{Delay: uint16(ms)}))
}

// MeasureDelay measures the transmission delay to a station with the
// delay acquisition procedure (IEC 60870-5-101:2003 7.4.12): it sends
// C_CD_NA_1 with cause activation carrying the sending time (second and
// millisecond of the minute, CP16Time2a), and the station's confirmation
// carries that time plus its reaction time. The one-way delay is half of
// the round trip less the reaction time.
//
// The formula is that of IEC 60870-5-5 6.13 as IEC 60870-5-101 refers to
// it; we do not hold IEC 60870-5-5, so it is an interpretation. Send the
// result with [Requester.SetDelay].
func (r *Requester) MeasureDelay(ctx context.Context, ca asdu.CommonAddr) (time.Duration, error) {
	ctx, cancel := r.bound(ctx)
	defer cancel()
	start := time.Now()
	sent := (start.Second()*1000 + start.Nanosecond()/int(time.Millisecond)) % 60000
	req := asdu.New(asdu.CauseActivation, ca, asdu.DelayAcquisition{Delay: uint16(sent & 0xFFFF)}) // CP16Time2a: 0..59999 by the modulo
	x, err := r.begin(ctx, req, nil, confirming)
	if err != nil {
		return 0, err
	}
	defer r.end(x)
	for {
		a, err := x.next(ctx)
		if err != nil {
			return 0, err
		}
		if a.Cause == asdu.CauseActivationTerm {
			continue
		}
		if err := Rejected(a); err != nil {
			return 0, err
		}
		roundTrip := time.Since(start)
		var reaction time.Duration
		if o, ok := a.First().(asdu.DelayAcquisition); ok {
			reaction = time.Duration((int(o.Delay)-sent+60000)%60000) * time.Millisecond
		}
		d := (roundTrip - reaction) / 2
		return max(d, 0), nil
	}
}

// ResetProcess sends a reset process command (C_RP_NA_1).
func (r *Requester) ResetProcess(ctx context.Context, ca asdu.CommonAddr, qualifier uint8) error {
	return r.Confirmed(ctx, asdu.New(asdu.CauseActivation, ca, asdu.ResetProcess{Qualifier: qualifier}))
}
