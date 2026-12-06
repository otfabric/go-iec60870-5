// SPDX-License-Identifier: MIT

package client

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"
	iec104 "github.com/otfabric/go-iec60870-5/iec104"
	"github.com/otfabric/go-iec60870-5/iec104/internal/link"
	"github.com/otfabric/go-iec60870-5/telecontrol"
)

// exchange collects the ASDUs that answer one request. IEC 60870-5-104 has
// no transaction identifier: answers are recognised by type identification,
// common address, information object address and cause of transmission.
type exchange struct {
	req   *asdu.ASDU
	match func(a *asdu.ASDU) bool
	// epoch is the started period of the link the request went out in; it
	// is very large until the request is sent, so that the end of an
	// earlier period leaves a request that is still on its way alone.
	epoch atomic.Uint64

	// bound limits the ASDUs queued for the request.
	bound queueBound
	// done reports whether a, matched by the exchange, is the answer that
	// ends the request (its own rule: the confirmation, the termination
	// after the confirmation, the data read, a refusal). It is called with
	// the client's lock held, in arrival order.
	done func(a *asdu.ASDU) bool

	// Under the client's lock. answered is set once done reported the
	// answer that ends the request. abandoned is set when the request
	// returned without that answer, or its started period ended first:
	// the exchange stays registered until the answer arrives, the
	// connection ends or the client is closed, and released is then
	// closed; timer ends the connection when the answer is overdue.
	answered  bool
	abandoned bool
	timer     *time.Timer
	released  chan struct{}
	// link is the connection the request was sent on: its answers arrive
	// on it or not at all.
	link *link.Link

	mu    sync.Mutex
	items []*asdu.ASDU
	err   error
	sig   chan struct{}
}

// queueBound limits the ASDUs an exchange queues: an ASDU beyond n is not
// queued, and the request ends with err once it has taken what is queued.
// A zero n is no bound.
type queueBound struct {
	n   int
	err error
}

const (
	// queueMargin is what a collecting request queues beyond MaxResult:
	// the confirmation, the termination and the mirrors of an earlier
	// request that may arrive while the request is still being sent.
	queueMargin = 8
	// answerQueue bounds the queue of a request that ends at its first
	// answer (a confirmation, a read): it only skips the termination or
	// the positive mirror of an earlier request ahead of it.
	answerQueue = 16
)

// collecting returns the bound of a request that collects up to the
// client's MaxResult ASDUs; there is none when MaxResult is not positive.
func (c *Client) collecting(req *asdu.ASDU) queueBound {
	n := c.opts.maxResult
	if n <= 0 {
		return queueBound{}
	}
	return queueBound{n: n + queueMargin, err: c.resultLimit(req)}
}

// resultLimit is the error of a request whose answer exceeds MaxResult.
func (c *Client) resultLimit(req *asdu.ASDU) error {
	return fmt.Errorf("%w: more than %d ASDUs answer %s", telecontrol.ErrResultLimit, c.opts.maxResult, req.Type)
}

// answering returns the bound of a request that ends at its first answer.
func answering(req *asdu.ASDU) queueBound {
	return queueBound{n: answerQueue, err: fmt.Errorf("%w: more than %d mirrors queued for %s",
		telecontrol.ErrResultLimit, answerQueue, req.Type)}
}

func (x *exchange) deliver(a *asdu.ASDU) {
	x.mu.Lock()
	if x.bound.n > 0 && len(x.items) >= x.bound.n {
		if x.err == nil {
			x.err = x.bound.err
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

// next returns the next collected ASDU, waiting for one if necessary.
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
			return nil, fmt.Errorf("iec104: waiting for answer to %s: %w", x.req.Type, ctx.Err())
		}
	}
}

// conflicting reports whether two requests would be answered by ASDUs
// that cannot be told apart ([telecontrol.Conflicting]: the same type
// identification and first object address, for the same station or for a
// station and the broadcast address). The steps of a file transfer are
// recognised by the address of the file only, whichever request began
// the transfer (a call or a file ready): two file transfer requests for
// the same address conflict whatever their type identifications.
func conflicting(p asdu.Params, a, b *asdu.ASDU) bool {
	if a.Type != b.Type && a.Type.IsFileTransfer() && b.Type.IsFileTransfer() {
		a = &asdu.ASDU{Type: b.Type, CommonAddr: a.CommonAddr, Objects: a.Objects}
	}
	return telecontrol.Conflicting(p, a, b)
}

// refused reports whether a, a mirror or a step of a file transfer, is
// the station's refusal: the P/N bit or an "unknown ..." cause.
func refused(a *asdu.ASDU) bool { return a.Negative || a.Cause.IsUnknown() }

// mirrored reports whether a is the controlled station's mirror of req: a
// confirmation, termination or rejection (the shared rules of
// [telecontrol.Mirrored]: a confirmation answers the request of its own
// kind, activation or deactivation; a refusal by role-based access control
// of IEC TS 60870-5-7 is a mirror as well).
func (c *Client) mirrored(req, a *asdu.ASDU) bool {
	return telecontrol.Mirrored(c.opts.asduParams, req, a)
}

// fromStation reports whether a is monitor-direction data from the station
// (or stations) req addressed, including parameters of measured values
// sent in answer to an interrogation ([telecontrol.FromStation]).
func (c *Client) fromStation(req, a *asdu.ASDU) bool {
	return telecontrol.FromStation(c.opts.asduParams, req, a)
}

// processData is fromStation for a request that is answered with process
// data: an interrogation or a read. What belongs to file transfer does not
// answer it, though a directory carries the cause "request" as the answer
// to a read does, and may list a file at the address that is being read.
func (c *Client) processData(req, a *asdu.ASDU) bool {
	return !a.Type.IsFileTransfer() && c.fromStation(req, a)
}

// begin registers an exchange for req, sends req and returns the exchange.
// also, when not nil, selects further ASDUs to collect besides the mirrors
// of req; done tells the answer that ends the request; bound limits how
// many are queued. The caller must call end.
func (c *Client) begin(ctx context.Context, req *asdu.ASDU, also, done func(a *asdu.ASDU) bool,
	bound queueBound) (*exchange, error) {
	if err := c.allows(req.Type); err != nil {
		return nil, err
	}
	req.Originator = c.opts.originator
	raw, err := req.Encode(c.opts.asduParams)
	if err != nil {
		return nil, err
	}
	// The answer is delivered by the goroutine a callback runs on, and by
	// none while a state notification is being delivered ahead of it.
	if c.inCallback() {
		return nil, fmt.Errorf("%w: %s", iec104.ErrInHandler, req.Type)
	}
	x := &exchange{req: req, bound: bound, done: done, sig: make(chan struct{}, 1)}
	x.epoch.Store(math.MaxUint64)
	x.match = func(a *asdu.ASDU) bool {
		return c.mirrored(req, a) || (also != nil && also(a))
	}

	c.mu.Lock()
	l := c.link
	switch {
	case c.closed:
		c.mu.Unlock()
		return nil, iec104.ErrClosed
	case l == nil:
		err := c.notConnected()
		c.mu.Unlock()
		return nil, err
	case c.abandoned >= telecontrol.MaxAbandoned:
		c.mu.Unlock()
		return nil, fmt.Errorf("%w: %w: %d ended requests await their answers",
			iec104.ErrBusy, iec104.ErrPending, telecontrol.MaxAbandoned)
	}
	for _, other := range c.exchanges {
		if !conflicting(c.opts.asduParams, other.req, req) {
			continue
		}
		abandoned := other.abandoned
		c.mu.Unlock()
		if abandoned {
			return nil, fmt.Errorf("%w: %w: %s ca=%d ioa=%d", iec104.ErrBusy, iec104.ErrPending,
				req.Type, req.CommonAddr, req.First().Address())
		}
		return nil, fmt.Errorf("%w: %s ca=%d ioa=%d", iec104.ErrBusy,
			req.Type, req.CommonAddr, req.First().Address())
	}
	x.link = l
	c.exchanges = append(c.exchanges, x)
	c.mu.Unlock()

	// The link stamps the exchange with the started period the request
	// goes out in, at the moment it does: the end of that period cannot
	// slip in between sending and stamping. A request the link did not
	// take is not answered.
	if err := l.SendStamped(ctx, raw, &x.epoch); err != nil {
		c.mu.Lock()
		c.remove(x, nil)
		c.mu.Unlock()
		return nil, err
	}
	return x, nil
}

// end unregisters the exchange of a request that returned err. A request
// that returned without the answer that ends it, neither with success nor
// with the station's refusal, keeps its exchange registered as abandoned:
// its answers are taken by no other request until the answer that ends it
// arrives, its connection ends or the client is closed. When the abandon
// timeout ([WithAbandonTimeout]) passes first, overdue ends the
// connection. The end of the started period held it already (failPending).
func (c *Client) end(x *exchange, err error) {
	var neg *iec104.NegativeError
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case x.abandoned:
	case x.answered || err == nil || errors.As(err, &neg) || !slices.Contains(c.exchanges, x):
		c.remove(x, nil) // nothing when the end of its connection removed it
	default:
		c.hold(x)
	}
}

// hold marks the registered exchange x abandoned: it waits for its answer
// up to the abandon timeout. The caller holds c.mu.
func (c *Client) hold(x *exchange) {
	x.abandoned = true
	x.released = make(chan struct{})
	c.abandoned++
	x.timer = time.AfterFunc(c.abandonTimeout(), func() { c.overdue(x) })
}

// overdue ends the connection of the abandoned exchange x when its answer
// did not arrive within the abandon timeout: what the station sends on it
// later could otherwise be taken for a later request. The exchange stays
// registered until the end of the connection releases it, as it does every
// request sent on it, so that no request can take its answer meanwhile.
// It does nothing for an exchange that was released already.
func (c *Client) overdue(x *exchange) {
	c.mu.Lock()
	registered := slices.Contains(c.exchanges, x)
	c.mu.Unlock()
	if !registered {
		return
	}
	c.staleTimeouts.Add(1)
	ioa := x.req.First().Address()
	timeout := c.abandonTimeout()
	c.log.Warn("answer of an ended request overdue, ending the connection", "type", x.req.Type.String(),
		"ca", x.req.CommonAddr, "ioa", ioa, "abandon_timeout", timeout.String())
	// A registered exchange was sent on the current connection: the end of
	// any other one released it.
	x.link.Abort(fmt.Errorf("%w: %w: %s ca=%d ioa=%d not answered within %s", iec104.ErrConnectionLost,
		iec104.ErrAnswerOverdue, x.req.Type, x.req.CommonAddr, ioa, timeout))
}

// abandonTimeout is how long an abandoned exchange waits for its answer.
func (c *Client) abandonTimeout() time.Duration {
	switch {
	case c.opts.abandonTimeout > 0:
		return c.opts.abandonTimeout
	case c.opts.requestTimeout > 0:
		return c.opts.requestTimeout
	}
	return telecontrol.DefaultAbandonTimeout
}

// remove unregisters x and reports whether it was registered; an
// abandoned x is released by late, its answer. The caller holds c.mu.
func (c *Client) remove(x *exchange, late *asdu.ASDU) bool {
	i := slices.Index(c.exchanges, x)
	if i < 0 {
		return false
	}
	c.exchanges = slices.Delete(c.exchanges, i, i+1)
	if x.abandoned {
		c.release(x, late, nil)
	}
	return true
}

// release ends the wait of an abandoned exchange that was unregistered,
// by its late answer or, when late is nil, without it for err, and queues
// the event for the ended handler ([WithEndedHandler]). The caller holds
// c.mu.
func (c *Client) release(x *exchange, late *asdu.ASDU, err error) {
	c.abandoned--
	x.timer.Stop()
	close(x.released)
	if c.opts.onEnded != nil {
		if late != nil {
			err = nil
		}
		c.ended = append(c.ended, telecontrol.Ended{Request: x.req, Late: late, Err: err})
	}
}

// takeExchanges unregisters every exchange, as the end of the connection
// or the close does, for err: it releases the abandoned ones and returns
// those whose requests still wait, for the caller to fail. The caller
// holds c.mu.
func (c *Client) takeExchanges(err error) (waiting []*exchange) {
	for _, x := range c.exchanges {
		if x.abandoned {
			c.release(x, nil, err)
		} else {
			waiting = append(waiting, x)
		}
	}
	c.exchanges = nil
	return waiting
}

// awaitRelease waits until no abandoned exchange conflicts with req, so
// that a repeated attempt does not take the answer of an earlier one.
// When it waited, it waits for a connection the client is re-establishing
// as well (awaitReconnect): the end of the connection may have released
// the exchange. It reports false when ctx ended or the client was closed
// first.
func (c *Client) awaitRelease(ctx context.Context, req *asdu.ASDU) bool {
	for waited := false; ; waited = true {
		var released chan struct{}
		c.mu.Lock()
		for _, x := range c.exchanges {
			if x.abandoned && conflicting(c.opts.asduParams, x.req, req) {
				released = x.released
				break
			}
		}
		c.mu.Unlock()
		if released == nil {
			return !waited || c.awaitReconnect(ctx)
		}
		c.at("retry-waits")
		select {
		case <-released:
		case <-ctx.Done():
			return false
		case <-c.closeCh:
			return false
		}
	}
}

// awaitReconnect waits, up to the request timeout, until the connection
// the client is re-establishing after a loss is back, so that the next
// attempt does not find it gone. It reports false when ctx ended or the
// client was closed first.
func (c *Client) awaitReconnect(ctx context.Context) bool {
	c.mu.Lock()
	back := c.back
	c.mu.Unlock()
	if back != nil {
		bounded, cancel := c.bound(ctx)
		defer cancel()
		select {
		case <-back:
		case <-bounded.Done():
		case <-c.closeCh:
		}
	}
	return ctx.Err() == nil && !c.isClosed()
}

// StaleDropped returns how many ASDUs the station sent in answer to a
// request that had already ended without its answer (at its deadline,
// say) since the client was created. No other request took them; they
// reached the [Handler].
func (c *Client) StaleDropped() uint64 { return c.staleDropped.Load() }

// StaleTimeouts returns how many times since the client was created the
// answer of a request that ended without it did not arrive within the
// abandon timeout ([WithAbandonTimeout]). Each time the client ended the
// connection the request was sent on, with an error wrapping
// [iec104.ErrAnswerOverdue]; the end of the connection released the
// request.
func (c *Client) StaleTimeouts() uint64 { return c.staleTimeouts.Load() }

// rejected returns the error for a mirror that refuses the request, or nil.
func rejected(a *asdu.ASDU) error {
	if a.Negative || a.Cause.IsUnknown() {
		return &iec104.NegativeError{ASDU: a}
	}
	return nil
}

// retryable reports whether a failed attempt of an idempotent request is
// worth repeating: the cause is the connection or a missing answer, not the
// station's refusal, the caller or the request itself.
func retryable(parent context.Context, err error) bool {
	var neg *iec104.NegativeError
	switch {
	case parent.Err() != nil, errors.As(err, &neg),
		errors.Is(err, iec104.ErrClosed), errors.Is(err, iec104.ErrBusy):
		return false
	case errors.Is(err, iec104.ErrNotConnected), errors.Is(err, iec104.ErrNotStarted),
		errors.Is(err, iec104.ErrConnectionLost), errors.Is(err, iec104.ErrTimeout),
		errors.Is(err, iec104.ErrProtocol), errors.Is(err, context.DeadlineExceeded):
		return true
	}
	return false
}

// run executes one request: it bounds every attempt by the request timeout,
// repeats an idempotent request as configured by WithRetry, with
// exponential backoff and equal jitter, and reports to the metrics and the
// log. attempt performs a single try.
func (c *Client) run(ctx context.Context, req *asdu.ASDU, idempotent bool, attempt func(ctx context.Context) error) error {
	rm, _ := c.opts.metrics.(iec104.RequestMetrics)
	remote := c.remoteAddr()
	begin := time.Now()
	// The hooks run later, on the client's lane: they get copies.
	t, ca := req.Type, req.CommonAddr
	if rm != nil {
		c.observeMetrics("RequestMetrics.OnRequest", func() { rm.OnRequest(remote, t, ca) })
	}

	attempts := 1
	var delay, maxDelay time.Duration
	if r := c.opts.retry; r != nil && idempotent {
		attempts, delay, maxDelay = r.Attempts, r.Backoff, r.MaxBackoff
	}
	var err error
	for i := 1; ; i++ {
		actx, cancel := c.bound(ctx)
		err = attempt(actx)
		cancel()
		if err == nil || i >= attempts || !retryable(ctx, err) {
			break
		}
		pause := c.opts.jitter(delay)
		c.log.WarnContext(ctx, "request failed, retrying", "type", req.Type.String(),
			"ca", req.CommonAddr, "attempt", i, "retry_in", pause.String(), "error", err)
		if rm != nil {
			n, aerr := i, err
			c.observeMetrics("RequestMetrics.OnRetry", func() { rm.OnRetry(remote, t, ca, n, aerr) })
		}
		timer := time.NewTimer(pause)
		select {
		case <-timer.C:
		case <-ctx.Done():
		case <-c.closeCh:
		}
		timer.Stop()
		if ctx.Err() != nil || c.isClosed() || !c.awaitRelease(ctx, req) {
			break // the last error says why the request did not succeed
		}
		delay = min(delay*2, maxDelay)
	}

	elapsed := time.Since(begin)
	if rm != nil {
		derr := err
		c.observeMetrics("RequestMetrics.OnRequestDone", func() { rm.OnRequestDone(remote, t, ca, elapsed, derr) })
	}
	if c.log.DebugEnabled() {
		kv := []any{"type", req.Type.String(), "ca", req.CommonAddr, "duration", elapsed.String()}
		if err != nil {
			kv = append(kv, "error", err)
		}
		c.log.DebugContext(ctx, "request", kv...)
	}
	return err
}

// confirmed sends req and waits for its confirmation.
func (c *Client) confirmed(ctx context.Context, req *asdu.ASDU, idempotent bool) error {
	return c.run(ctx, req, idempotent, func(ctx context.Context) error { return c.confirmedOnce(ctx, req) })
}

// confirming ends a request that waits for its confirmation: any mirror
// but an activation termination, which concludes an earlier request.
func confirming(a *asdu.ASDU) bool { return a.Cause != asdu.CauseActivationTerm }

func (c *Client) confirmedOnce(ctx context.Context, req *asdu.ASDU) (err error) {
	x, err := c.begin(ctx, req, nil, confirming, answering(req))
	if err != nil {
		return err
	}
	defer func() { c.end(x, err) }()
	for {
		a, err := x.next(ctx)
		if err != nil {
			return err
		}
		// A termination is not an answer to this request: it concludes an
		// earlier one for the same object, whose confirmation the caller
		// already has.
		if a.Cause == asdu.CauseActivationTerm {
			continue
		}
		return rejected(a)
	}
}

// Command sends a process command with cause "activation" and waits for the
// activation confirmation. obj must be one of [asdu.SingleCommand],
// [asdu.DoubleCommand], [asdu.StepCommand], [asdu.SetpointNormalized],
// [asdu.SetpointScaled], [asdu.SetpointFloat] or [asdu.BitstringCommand].
// A command whose Time is set is sent as the CP56Time2a variant.
//
// A negative confirmation or an "unknown ..." answer is returned as
// [*iec104.NegativeError].
//
// For select-before-operate call Command twice: first with Select set, then
// without. The activation termination some stations send after executing
// is not awaited; it reaches the [Handler].
func (c *Client) Command(ctx context.Context, ca asdu.CommonAddr, obj asdu.InformationObject) error {
	return c.command(ctx, asdu.CauseActivation, ca, obj)
}

// Parameter loads a parameter of measured value ([asdu.ParameterNormalized],
// [asdu.ParameterScaled] or [asdu.ParameterFloat]: a threshold, smoothing
// factor or limit of a measured value) or sends a parameter activation
// ([asdu.ParameterActivation]) with cause "activation", and waits for the
// activation confirmation (IEC 60870-5-104:2000 7.9; IEC 60870-5-101:2003
// 7.4.9 and 7.4.10).
//
// A negative confirmation or an "unknown ..." answer is returned as
// [*iec104.NegativeError].
func (c *Client) Parameter(ctx context.Context, ca asdu.CommonAddr, obj asdu.InformationObject) error {
	if obj == nil {
		return fmt.Errorf("%w: nil parameter", asdu.ErrInvalidValue)
	}
	req := asdu.New(asdu.CauseActivation, ca, obj)
	if !req.Type.IsParameter() {
		return fmt.Errorf("%w: %T is not a parameter", asdu.ErrTypeMismatch, obj)
	}
	return c.confirmed(ctx, req, false)
}

// Deactivate cancels a previously selected command: it sends obj with cause
// "deactivation" and waits for the deactivation confirmation.
func (c *Client) Deactivate(ctx context.Context, ca asdu.CommonAddr, obj asdu.InformationObject) error {
	return c.command(ctx, asdu.CauseDeactivation, ca, obj)
}

func (c *Client) command(ctx context.Context, cause asdu.Cause, ca asdu.CommonAddr, obj asdu.InformationObject) error {
	if obj == nil {
		return fmt.Errorf("%w: nil command", asdu.ErrInvalidValue)
	}
	req := asdu.New(cause, ca, obj)
	if !req.Type.IsProcessCommand() {
		return fmt.Errorf("%w: %T is not a process command", asdu.ErrTypeMismatch, obj)
	}
	return c.confirmed(ctx, req, false)
}

// collect runs a request that the station answers with a confirmation, a
// stream of data and a termination, and returns the data.
func (c *Client) collect(ctx context.Context, req *asdu.ASDU, cause asdu.Cause, idempotent bool) ([]*asdu.ASDU, error) {
	var data []*asdu.ASDU
	err := c.run(ctx, req, idempotent, func(ctx context.Context) (err error) {
		// A repeated attempt starts over: what a failed one collected is dropped.
		data, err = c.collectOnce(ctx, req, cause)
		return err
	})
	return data, err
}

func (c *Client) collectOnce(ctx context.Context, req *asdu.ASDU, cause asdu.Cause) (data []*asdu.ASDU, err error) {
	ended := false // the exchange's view, under the client's lock
	x, err := c.begin(ctx, req, func(a *asdu.ASDU) bool {
		return a.Cause == cause && c.processData(req, a)
	}, func(a *asdu.ASDU) bool {
		switch {
		case a.Type != req.Type:
			return false
		case rejected(a) != nil:
			return true
		case a.Cause != asdu.CauseActivationTerm:
			ended = true // confirmed: the next termination ends it
			return false
		}
		return ended
	}, c.collecting(req))
	if err != nil {
		return nil, err
	}
	defer func() { c.end(x, err) }()

	confirmed := false
	for {
		a, err := x.next(ctx)
		if err != nil {
			return data, err
		}
		if a.Type != req.Type {
			if limit := c.opts.maxResult; limit > 0 && len(data) >= limit {
				return data, c.resultLimit(req)
			}
			data = append(data, a)
			continue
		}
		if err := rejected(a); err != nil {
			return data, err
		}
		switch {
		case a.Cause != asdu.CauseActivationTerm:
			confirmed = true
		case confirmed:
			return data, nil
		}
		// A termination before the confirmation concludes an earlier
		// request of the same kind, not this one.
	}
}

// Interrogate runs an interrogation (C_IC_NA_1): it sends the command,
// waits for the confirmation and collects the ASDUs the station sends with
// the matching "interrogated by ..." cause until the activation
// termination arrives.
//
// qoi is [asdu.QOIStation] for a general interrogation or
// [asdu.QOIGroup](n) for one group. With ca set to [asdu.Broadcast] the
// answers of all stations are collected until the first termination.
//
// The collected ASDUs are also delivered to the [Handler]: the same values,
// shared, so neither side may modify them. A large station can take longer
// than the default request timeout: pass a context with a suitable
// deadline. On error the ASDUs collected so far are returned alongside it.
// A station that sends more ASDUs than [WithMaxResult] allows ends the
// request there with an error wrapping [telecontrol.ErrResultLimit].
func (c *Client) Interrogate(ctx context.Context, ca asdu.CommonAddr, qoi asdu.QOI) ([]*asdu.ASDU, error) {
	req := asdu.New(asdu.CauseActivation, ca, asdu.Interrogation{Qualifier: qoi})
	return c.collect(ctx, req, qoi.Cause(), true)
}

// CounterInterrogate runs a counter interrogation (C_CI_NA_1). request is
// [asdu.CounterGeneral] or a counter group 1..4; freeze is one of the
// asdu.Freeze* qualifiers.
//
// With [asdu.FreezeRead] it is a counter request: it collects the
// integrated totals the station sends in answer until the activation
// termination arrives, following the same collection rules as
// [Client.Interrogate]. With a freeze or reset qualifier it is a counter
// freeze command, which the station only confirms (IEC 60870-5-104 7.8;
// IEC 60870-5-101:2003 7.4.8, mode C, figures 95 and 96): it returns at the
// confirmation with no ASDUs and is never retried. Collect the frozen
// values with a following request; a termination or totals a station
// sends anyway reach the Handler.
func (c *Client) CounterInterrogate(ctx context.Context, ca asdu.CommonAddr, request, freeze uint8) ([]*asdu.ASDU, error) {
	obj := asdu.CounterInterrogation{Request: request, Freeze: freeze}
	req := asdu.New(asdu.CauseActivation, ca, obj)
	if freeze != asdu.FreezeRead {
		// A freeze or reset changes the counters: it is not repeated.
		return nil, c.confirmed(ctx, req, false)
	}
	return c.collect(ctx, req, obj.Cause(), true)
}

// Read requests the current value of one information object (C_RD_NA_1)
// and returns the ASDU the station sends with cause "request" for that
// address. An unknown address is reported as [*iec104.NegativeError]. The
// ASDU is also delivered to the [Handler], the same value, shared: neither
// side may modify it.
func (c *Client) Read(ctx context.Context, ca asdu.CommonAddr, ioa asdu.IOA) (*asdu.ASDU, error) {
	req := asdu.New(asdu.CauseRequest, ca, asdu.Read{IOA: ioa})
	var answer *asdu.ASDU
	err := c.run(ctx, req, true, func(ctx context.Context) (err error) {
		answer, err = c.readOnce(ctx, req, ioa)
		return err
	})
	return answer, err
}

func (c *Client) readOnce(ctx context.Context, req *asdu.ASDU, ioa asdu.IOA) (_ *asdu.ASDU, err error) {
	x, err := c.begin(ctx, req, func(a *asdu.ASDU) bool {
		if a.Cause != asdu.CauseRequest || !c.processData(req, a) {
			return false
		}
		for _, o := range a.Objects {
			if o.Address() == ioa {
				return true
			}
		}
		return false
	}, func(a *asdu.ASDU) bool { return a.Type != req.Type || rejected(a) != nil }, answering(req))
	if err != nil {
		return nil, err
	}
	defer func() { c.end(x, err) }()
	for {
		a, err := x.next(ctx)
		if err != nil {
			return nil, err
		}
		if a.Type != req.Type {
			return a, nil
		}
		// A mirrored read command is a rejection; a positive mirror is not
		// defined by the standard and is skipped.
		if err := rejected(a); err != nil {
			return nil, err
		}
	}
}

// ClockSync sets the clock of the station to t (C_CS_NA_1) and waits for
// the confirmation. The time is sent in the zone of the ASDU parameters,
// UTC by default.
func (c *Client) ClockSync(ctx context.Context, ca asdu.CommonAddr, t time.Time) error {
	return c.confirmed(ctx, asdu.New(asdu.CauseActivation, ca, asdu.ClockSync{Time: asdu.At(t)}), false)
}

// TestCommand sends a test command with time tag (C_TS_TA_1) and waits for
// the confirmation. Unlike [Client.TestLink] it exercises the application
// layer of the station end to end. The test sequence counter (TSC) of the
// first test command of a Client is 0 and counts up by one per command
// (IEC 60870-5-104 ed. 1, 8.8).
func (c *Client) TestCommand(ctx context.Context, ca asdu.CommonAddr) error {
	c.mu.Lock()
	seq := c.testSeq
	c.testSeq++
	c.mu.Unlock()
	return c.confirmed(ctx, asdu.New(asdu.CauseActivation, ca,
		asdu.TestCommand{Counter: seq, Time: asdu.Now()}), true)
}

// ResetProcess sends a reset process command (C_RP_NA_1) and waits for the
// confirmation. qualifier is [asdu.ResetProcessGeneral] or
// [asdu.ResetPendingEvents].
func (c *Client) ResetProcess(ctx context.Context, ca asdu.CommonAddr, qualifier uint8) error {
	return c.confirmed(ctx, asdu.New(asdu.CauseActivation, ca, asdu.ResetProcess{Qualifier: qualifier}), false)
}
