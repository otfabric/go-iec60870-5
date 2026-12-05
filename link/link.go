// SPDX-License-Identifier: MIT

package link

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	iec60870 "github.com/otfabric/go-iec60870-5"
	"github.com/otfabric/go-iec60870-5/ft12"
	"github.com/otfabric/go-iec60870-5/internal/callback"
	"github.com/otfabric/go-iec60870-5/internal/logx"
)

// Errors. They are wrapped with detail; test with errors.Is.
var (
	// ErrClosed reports an operation on a closed station.
	ErrClosed = errors.New("link: closed")
	// ErrCallbackExited reports a station stopped because a callback
	// ended the goroutine it ran on (runtime.Goexit) instead of returning;
	// Err reports it wrapped in ErrClosed.
	ErrCallbackExited = errors.New("link: callback ended its goroutine")
	// ErrTimeout reports that the secondary did not answer within
	// Config.Timeout after Config.Retries repetitions.
	ErrTimeout = errors.New("link: no response")
	// ErrNack reports a secondary that answered NACK (function code 1),
	// "message not accepted".
	// FT1.2 responses carry no frame count bit or sequence number, so one
	// received after a message was written may answer an earlier message,
	// and the message written may have been taken. Do not repeat it on
	// this error: its outcome, if any, still comes (from the IEC 101
	// client, through the Handler and Config.OnEnded).
	ErrNack = errors.New("link: message not accepted (NACK)")
	// ErrNotFunctioning reports function code 14: link service not
	// functioning.
	// FT1.2 responses carry no frame count bit or sequence number, so one
	// received after a message was written may answer an earlier message,
	// and the message written may have been taken. Do not repeat it on
	// this error: its outcome, if any, still comes (from the IEC 101
	// client, through the Handler and Config.OnEnded).
	ErrNotFunctioning = errors.New("link: link service not functioning")
	// ErrNotImplemented reports function code 15: link service not
	// implemented.
	// FT1.2 responses carry no frame count bit or sequence number, so one
	// received after a message was written may answer an earlier message,
	// and the message written may have been taken. Do not repeat it on
	// this error: its outcome, if any, still comes (from the IEC 101
	// client, through the Handler and Config.OnEnded).
	ErrNotImplemented = errors.New("link: link service not implemented")
	// ErrUnexpected reports a response that does not answer the request:
	// a wrong function code or the address of another station. When only
	// such responses came until the last time-out, the error also wraps
	// [ErrTimeout]: the secondary did not answer the message.
	ErrUnexpected = errors.New("link: unexpected response")
	// ErrInvalidConfig reports a Config a station cannot be built with.
	ErrInvalidConfig = errors.New("link: invalid configuration")
	// ErrDataFlow reports a secondary with DFC set: it cannot accept
	// further user data now, and did not clear DFC while the primary
	// requested the status of link (IEC 60870-5-101:2003 6.2.1, figures 5
	// and 8).
	ErrDataFlow = errors.New("link: data flow control (DFC) set")
	// ErrNoData reports user data without octets: a frame without an ASDU
	// is a fixed-length frame (IEC 60870-5-101:2003 6.1), so send/confirm
	// and send/no reply of user data need at least one octet.
	ErrNoData = errors.New("link: empty user data")
)

// Defaults of [Config].
const (
	DefaultTimeout = time.Second
	DefaultRetries = 3
)

// Config holds the link parameters.
type Config struct {
	// FT12 holds the address field size.
	FT12 ft12.Params

	// Timeout is how long a primary waits for the response to a message
	// before it repeats it. Zero means [DefaultTimeout]. It must exceed the
	// round trip plus the transmission time of the longest frame
	// (IEC 60870-5-101:2003 6.2.2, formulas (1) and (2)): about 2.25 s at
	// 1200 bit/s with 240-octet frames. The 1 s default suits 9600 bit/s
	// and faster, and transports such as TCP.
	Timeout time.Duration

	// Retries is how often a primary repeats a message that was not
	// answered. Zero means [DefaultRetries]; negative means none.
	Retries int

	// SingleCharAck makes a secondary answer with the single character
	// E5h instead of a fixed-length ACK, and instead of a fixed-length
	// "no data" NACK when neither ACD nor DFC is set (IEC 60870-5-2 5.1).
	// Primaries always accept E5h.
	SingleCharAck bool

	// SenderAddr makes a balanced station's responses (secondary
	// messages) carry its own link address instead of the peer's. By
	// default they carry the address of the receiver, the peer:
	// IEC 60870-5-101:2003 6.2.1.2 asks for the receiver's address "in
	// primary and secondary messages". lib60870-C v2.4.1 answers with its
	// own address and accepts either. Responses with either address are
	// accepted whatever this says. Unbalanced stations ignore it.
	SenderAddr bool

	// FrameGap is how long the line may stay idle inside a frame: octets
	// of a frame whose next octet comes later are discarded as a frame
	// that never ended (IEC 60870-5-1 6.2.4.2, rules R2 and R4, which
	// leave no idle interval between the characters of a frame). Without
	// it a start character in line noise, or a peer that stopped in the
	// middle of a frame, makes the station take the octets of the next
	// frames as the rest of that one: with L = 255 the next 261 octets.
	// Zero means Timeout; negative disables the check. Over a transport
	// that splits frames with pauses (a terminal server on a congested
	// network) choose it above the longest pause.
	FrameGap time.Duration

	// OnFrame, when set, is called for every frame sent (tx true) and
	// received. It runs on the station's goroutines and must not block.
	// It may call Close, which then does not wait for the goroutine the
	// call runs on (see [Primary.Close]). A frame sent is reported just
	// before it is written, with no lock of the station held; one that
	// Close stops while OnFrame runs is reported and not written. f.Data
	// of a sent frame is the
	// caller's data, of a received one the copy the station delivers:
	// neither may be modified.
	OnFrame func(tx bool, f ft12.Frame)

	// OnDiscard, when set, is called for octets that do not form a
	// valid frame (line noise, checksum errors). It runs on the
	// station's reader goroutine and may call Close, as OnFrame may. b
	// is the decoder's buffer, valid only during the call: copy what is
	// kept.
	OnDiscard func(b []byte, err error)

	// OnStopped, when set, is called once when the station has stopped
	// (Close, Shutdown, a transport error, a callback that did not return
	// normally) and its goroutines will call nothing more: on the one of
	// them that ends last, or on the caller of Close or Shutdown when none
	// is left that Close would wait for. A goroutine that a Close of a
	// transport that is not an io.Closer does not wait for (one blocked in
	// Read or Write, or inside OnFrame on the writer) does not hold it
	// back. It may call Close and Shutdown, which return at once there.
	OnStopped func()

	// Logger receives the log entries of the station. A callback (OnFrame,
	// OnDiscard, the station's handler) that does not return normally is
	// logged as an error with its stack, and stops the station: Done is
	// closed and Err reports it, wrapping [ErrClosed]. A Read or Write of
	// the transport that panics is handled the same way. Nil is silent.
	// The Logger is called on a goroutine of its own, never on the reader
	// or the writer; see [iec60870.Logger] and DroppedLogEntries.
	Logger iec60870.Logger
}

func (c Config) withDefaults() (Config, error) {
	if err := c.FT12.Validate(); err != nil {
		return c, fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}
	if c.Timeout < 0 {
		return c, fmt.Errorf("%w: negative timeout", ErrInvalidConfig)
	}
	if c.Timeout == 0 {
		c.Timeout = DefaultTimeout
	}
	switch {
	case c.FrameGap == 0:
		c.FrameGap = c.Timeout
	case c.FrameGap < 0:
		c.FrameGap = 0
	}
	switch {
	case c.Retries == 0:
		c.Retries = DefaultRetries
	case c.Retries < 0:
		c.Retries = 0
	}
	return c, nil
}

// Broadcast returns the broadcast link address for the address size:
// all ones.
func (c Config) Broadcast() uint16 { return c.FT12.MaxAddr() }

// Status is the state a secondary reports in its responses.
type Status struct {
	// ACD (access demand): the secondary has class 1 data.
	ACD bool
	// DFC (data flow control): the secondary cannot accept more user data.
	DFC bool
}

// port owns the transport: one goroutine reads frames, writes are
// serialized.
type port struct {
	cfg Config
	rw  io.ReadWriter
	log *logx.Logger

	// readerID and writerID are the goroutines of run and writer, so that
	// close called from a callback on one of them does not wait for it.
	readerID, writerID atomic.Uint64

	tx chan ft12.Frame // frames for the writer goroutine

	done      chan struct{}
	closeOnce sync.Once
	// rwOnce closes the transport once, whether Close or a write error
	// closes it first.
	rwOnce   sync.Once
	errMu    sync.Mutex
	readErr  error // the transport error that stopped the station
	readDone chan struct{}
	// writeDone is closed when the writer goroutine has returned: close
	// waits for it, so no frame is written or traced after Close.
	writeDone chan struct{}
	// wmu is held by the writer from its last check of done until it
	// calls Write; writing tells close, for a transport that is not an
	// io.Closer, that the writer is inside a Write it cannot interrupt,
	// and tracing that it is inside OnFrame, after which it checks done
	// again before it writes.
	wmu     sync.Mutex
	writing bool
	tracing bool

	// live counts the reader and the writer until each has ended or the
	// close no longer waits for it (attached cleared); the last one calls
	// OnStopped.
	live                    atomic.Int32
	readAttach, writeAttach atomic.Bool
	stoppedID               atomic.Uint64 // the goroutine that calls OnStopped
}

func newPort(rw io.ReadWriter, cfg Config, component string) *port {
	p := &port{cfg: cfg, rw: rw, log: logx.New(cfg.Logger, component), tx: make(chan ft12.Frame, 16), done: make(chan struct{}), readDone: make(chan struct{}), writeDone: make(chan struct{})}
	p.live.Store(2)
	p.readAttach.Store(true)
	p.writeAttach.Store(true)
	go p.writer()
	return p
}

// detach stops counting the reader or the writer (attached is its flag)
// towards OnStopped, once: when it ends, or when the close stops waiting
// for it.
func (p *port) detach(attached *atomic.Bool) {
	if !attached.CompareAndSwap(true, false) {
		return
	}
	if p.live.Add(-1) != 0 {
		return
	}
	if f := p.cfg.OnStopped; f != nil {
		p.stoppedID.Store(callback.Goroutine())
		_ = callback.Call(p.log, "OnStopped", f)
	}
}

// writer sends queued frames. Writes are decoupled from the reader so a
// station never blocks its own receive path on a full transport (balanced
// stations answer from the reader while their peer does the same).
func (p *port) writer() {
	defer p.detach(&p.writeAttach)
	defer close(p.writeDone)
	normal := false
	defer func() {
		if !normal {
			p.log.Error("callback ended its goroutine", "goroutine", "writer")
			p.fail(ErrCallbackExited)
		}
	}()
	p.writeLoop()
	normal = true
}

func (p *port) writeLoop() {
	p.writerID.Store(callback.Goroutine())
	var buf []byte
	for {
		select {
		case <-p.done:
			return
		case f := <-p.tx:
			// select picks at random among ready cases: a frame queued
			// before the station stopped is not sent after it.
			if p.stopped() {
				return
			}
			buf, _ = f.Append(buf[:0], p.cfg.FT12) // validated by write
			if p.cfg.OnFrame != nil {
				// Outside wmu: a Close waits for neither the call nor
				// the write that follows it (see close).
				p.wmu.Lock()
				p.tracing = true
				p.wmu.Unlock()
				err := callback.Call(p.log, "OnFrame", func() { p.cfg.OnFrame(true, f) })
				p.wmu.Lock()
				p.tracing = false
				p.wmu.Unlock()
				if err != nil {
					p.fail(err)
					return
				}
			}
			p.wmu.Lock()
			if p.stopped() {
				p.wmu.Unlock()
				return // reported to OnFrame, not written
			}
			p.writing = true
			p.wmu.Unlock()
			err := p.writeTransport(buf)
			p.wmu.Lock()
			p.writing = false
			p.wmu.Unlock()
			if errors.Is(err, errTransportPanic) {
				p.fail(err)
				return
			}
			if err != nil {
				select {
				case <-p.done:
				default:
					p.setErr(fmt.Errorf("link: write: %w", err))
				}
				p.shutdown()
				_ = p.closeTransport() // unblock the reader
				return
			}
		}
	}
}

// stopped reports whether the port was closed or stopped.
func (p *port) stopped() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// errTransportPanic marks the error of a transport Read or Write that
// panicked: the station stops as for a callback that did not return
// normally.
var errTransportPanic = errors.New("link: the transport failed")

// writeTransport writes b to the transport. A Write that panics is logged with its
// stack and returned as an error wrapping errTransportPanic.
func (p *port) writeTransport(b []byte) (err error) {
	if cerr := callback.Call(p.log, "transport Write", func() { _, err = p.rw.Write(b) }); cerr != nil {
		return fmt.Errorf("%w: %w", errTransportPanic, cerr)
	}
	return err
}

// readFrame reads the next frame from d. A transport Read that panics is
// logged with its stack and returned as an error wrapping
// errTransportPanic.
func (p *port) readFrame(d *ft12.Decoder) (f ft12.Frame, err error) {
	if cerr := callback.Call(p.log, "transport Read", func() { f, err = d.Next() }); cerr != nil {
		return ft12.Frame{}, fmt.Errorf("%w: %w", errTransportPanic, cerr)
	}
	return f, err
}

// run reads frames until the transport fails or the port is closed, and
// hands each to deliver, the station's handling of a frame, which calls
// the application's handler. Data is copied. A frame read after the
// station stopped is not delivered.
func (p *port) run(handler string, deliver func(ft12.Frame)) {
	defer p.detach(&p.readAttach)
	defer close(p.readDone)
	// A callback that ends the reader (runtime.Goexit) would leave the
	// station without one: it is stopped instead.
	normal := false
	defer func() {
		if !normal {
			p.log.Error("callback ended its goroutine", "goroutine", "reader")
			p.fail(ErrCallbackExited)
		}
	}()
	p.readLoop(handler, deliver)
	normal = true
}

func (p *port) readLoop(handler string, deliver func(ft12.Frame)) {
	p.readerID.Store(callback.Goroutine())
	d := ft12.NewDecoder(p.rw, p.cfg.FT12)
	if f := p.cfg.OnDiscard; f != nil {
		d.OnDiscard = func(b []byte, err error) {
			if cerr := callback.Call(p.log, "OnDiscard", func() { f(b, err) }); cerr != nil {
				p.fail(cerr)
			}
		}
	}
	d.Gap = p.cfg.FrameGap
	for {
		f, err := p.readFrame(d)
		if errors.Is(err, errTransportPanic) {
			p.fail(err)
			return
		}
		if err != nil {
			select {
			case <-p.done:
			default:
				p.setErr(err)
			}
			p.shutdown()
			return
		}
		select {
		case <-p.done:
			return // closed, or stopped by a callback
		default:
		}
		if f.Data != nil {
			f.Data = append([]byte(nil), f.Data...)
		}
		if p.cfg.OnFrame != nil {
			if err := callback.Call(p.log, "OnFrame", func() { p.cfg.OnFrame(false, f) }); err != nil {
				p.fail(err)
				return
			}
		}
		if err := callback.Call(p.log, handler, func() { deliver(f) }); err != nil {
			p.fail(err)
			return
		}
	}
}

// fail stops the station after a callback did not return normally: err,
// wrapped in ErrClosed, is what Err reports.
func (p *port) fail(err error) {
	select {
	case <-p.done:
	default:
		p.setErr(fmt.Errorf("%w: %w", ErrClosed, err))
	}
	p.shutdown()
	_ = p.closeTransport() // unblock the reader
}

// write queues f for the writer goroutine. It waits for room in the send
// queue until the station stops or ctx ends: a peer that stops reading
// fills the queue, and an exchange must still end with its context. The
// reader's responses pass context.Background(): while the queue is full
// the reader waits, which holds back the peer's next messages.
func (p *port) write(ctx context.Context, f ft12.Frame) error {
	if _, err := f.Encode(p.cfg.FT12); err != nil {
		return err
	}
	// Checked first: select picks at random among ready cases.
	select {
	case <-p.done:
		return ErrClosed
	default:
	}
	select {
	case <-p.done:
		return ErrClosed
	case <-ctx.Done():
		return ctx.Err()
	case p.tx <- f:
		return nil
	}
}

func (p *port) setErr(err error) {
	p.errMu.Lock()
	defer p.errMu.Unlock()
	if p.readErr == nil {
		p.readErr = err
	}
}

func (p *port) shutdown() { p.closeOnce.Do(func() { close(p.done) }) }

// closeTransport closes the transport when it is an io.Closer, which
// unblocks the reader. Only the first call closes it and returns its
// error; later calls return nil. A Close that panics is logged with its
// stack and returned as an error wrapping errTransportPanic; one that
// ends its goroutine (runtime.Goexit) still counts as the first.
func (p *port) closeTransport() error {
	var err error
	p.rwOnce.Do(func() {
		if c, ok := p.rw.(io.Closer); ok {
			if cerr := callback.Call(p.log, "transport Close", func() { err = c.Close() }); cerr != nil {
				err = fmt.Errorf("%w: %w", errTransportPanic, cerr)
			}
		}
	})
	return err
}

// close stops the station and waits for its reader and writer goroutines.
// It is safe to call more than once and from several goroutines: the
// first call closes the transport and returns its error, later calls
// return nil. The reader returns only when closing the transport unblocks
// its Read: without an io.Closer, close does not wait for it, and it ends
// when its pending Read returns, delivering nothing more. Likewise without
// an io.Closer close does not wait for a writer blocked in Write (a peer
// that stops reading): it ends when that Write returns, writing and
// tracing nothing more. Called on the reader or the writer goroutine
// (from a callback), close does not wait for that goroutine, which ends
// when the callback has returned.
func (p *port) close() error {
	err := p.stop()
	id := callback.Goroutine()
	if id == p.stoppedID.Load() {
		return err // from OnStopped: the goroutines have ended
	}
	_, closer := p.rw.(io.Closer)
	if closer && id != p.readerID.Load() {
		<-p.readDone
	}
	if id != p.writerID.Load() {
		if !closer {
			// Holding wmu, the writer is either inside OnFrame or Write,
			// or past its last check of done: in each case it starts no
			// further write.
			p.wmu.Lock()
			inWrite := p.writing || p.tracing
			p.wmu.Unlock()
			if inWrite {
				return err
			}
		}
		<-p.writeDone
	}
	return err
}

// stop stops the station without waiting for its goroutines and returns
// the error of the transport's Close, from the first call only. On a
// transport that is not an io.Closer the close does not wait for the
// reader, nor for a writer inside Write or OnFrame: they no longer hold
// back OnStopped.
func (p *port) stop() error {
	p.shutdown()
	err := p.closeTransport()
	if _, closer := p.rw.(io.Closer); !closer {
		p.wmu.Lock()
		inWrite := p.writing || p.tracing
		p.wmu.Unlock()
		if inWrite {
			p.detach(&p.writeAttach)
		}
		p.detach(&p.readAttach)
	}
	return err
}

// Err returns the error that stopped the reader (a transport error, or a
// callback that did not return normally), nil while it runs or after
// Close.
func (p *port) err() error {
	select {
	case <-p.readDone:
		p.errMu.Lock()
		defer p.errMu.Unlock()
		return p.readErr
	default:
		return nil
	}
}

// exchanger sends primary messages and waits for their responses.
type exchanger struct {
	p    *port
	dir  bool
	mu   sync.Mutex // one exchange at a time
	resp chan ft12.Frame
	// alt, when altOK, is a second address a response may carry: a
	// balanced peer answers with its own address or, as
	// IEC 60870-5-101:2003 6.2.1.2 reads, with ours (the receiver's).
	alt   uint16
	altOK bool
}

func newExchanger(p *port, dir bool) *exchanger {
	return &exchanger{p: p, dir: dir, resp: make(chan ft12.Frame, respQueue)}
}

// respQueue is how many secondary frames wait for an exchange to look at
// them: a late answer followed by the real one must both get there.
const respQueue = 8

// offer hands a secondary frame to the exchange; when frames pile up
// beyond respQueue (nobody is waiting) it is dropped.
func (x *exchanger) offer(f ft12.Frame) {
	select {
	case x.resp <- f:
	default:
	}
}

// drain discards the frames that arrived while no message was
// outstanding, or answer an earlier one.
func (x *exchanger) drain() {
	for {
		select {
		case <-x.resp:
		default:
			return
		}
	}
}

// exchange sends a primary message and returns its response, repeating
// the identical frame after each time-out.
func (x *exchanger) exchange(ctx context.Context, addr uint16, fn byte, fcb bool, data []byte) (ft12.Frame, error) {
	f := ft12.Frame{Kind: ft12.KindFixed, Addr: addr}
	if data != nil {
		f.Kind, f.Data = ft12.KindVariable, data
	}
	f.Control = byte(PrimaryControl(fn, fcb && fcvRequired(fn), fcvRequired(fn), x.dir))
	timer := time.NewTimer(x.p.cfg.Timeout)
	defer timer.Stop()
	var stray *ft12.Frame // the last response that cannot answer fn
	for attempt := 0; ; attempt++ {
		x.drain() // late answers to earlier attempts or messages
		if err := x.p.write(ctx, f); err != nil {
			return ft12.Frame{}, err
		}
		timer.Reset(x.p.cfg.Timeout)
	wait:
		select {
		case r := <-x.resp:
			if r.Kind != ft12.KindSingle && r.Addr != addr && (!x.altOK || r.Addr != x.alt) {
				goto wait // another station's answer on a shared line
			}
			if !answers(fn, r) {
				// A late repetition of the answer to an earlier message,
				// say: the answer to this one may still come.
				stray = &r
				goto wait
			}
			return r, nil
		case <-timer.C:
			if attempt >= x.p.cfg.Retries {
				if stray != nil {
					// Only answers to something else came: no response to
					// this message, as if none had come (the error wraps
					// ErrTimeout, so the caller re-initializes the link).
					return *stray, fmt.Errorf("%w: %w: %v to function %d after %d attempt(s)", ErrUnexpected, ErrTimeout, *stray, fn, attempt+1)
				}
				return ft12.Frame{}, fmt.Errorf("%w: function %d to address %d after %d attempt(s)", ErrTimeout, fn, addr, attempt+1)
			}
		case <-ctx.Done():
			return ft12.Frame{}, ctx.Err()
		case <-x.p.done:
			if err := x.p.err(); err != nil {
				return ft12.Frame{}, fmt.Errorf("%w: %w", ErrClosed, err)
			}
			return ft12.Frame{}, ErrClosed
		}
	}
}

// answers reports whether r can be the response to a primary message with
// function fn (IEC 60870-5-101:2003 tables 3 and 4, figures 5 and 8): ACK
// or NACK to send/confirm, status of link to request status of link and to
// request for access demand, user data or "no data" to a request for user
// data. Functions 14 and 15 answer anything; the single character E5h
// stands for ACK or for "no data".
func answers(fn byte, r ft12.Frame) bool {
	if r.Kind == ft12.KindSingle {
		return fn != FuncRequestStatus && fn != FuncAccessDemand
	}
	got := Control(r.Control).Func()
	if got == FuncNotFunctioning || got == FuncNotImplemented {
		return true
	}
	switch fn {
	case FuncRequestStatus, FuncAccessDemand:
		return got == FuncStatus
	case FuncRequestClass1, FuncRequestClass2:
		return got == FuncUserData || got == FuncNoData
	}
	return got == FuncAck || got == FuncNack
}

// classify turns a secondary's negative answer into an error.
func classify(r ft12.Frame) error {
	if r.Kind == ft12.KindSingle {
		return nil
	}
	c := Control(r.Control)
	switch c.Func() {
	case FuncNack:
		return ErrNack
	case FuncNotFunctioning:
		return ErrNotFunctioning
	case FuncNotImplemented:
		return ErrNotImplemented
	}
	return nil
}

func statusOf(r ft12.Frame) Status {
	if r.Kind == ft12.KindSingle {
		return Status{}
	}
	c := Control(r.Control)
	return Status{ACD: c.ACD(), DFC: c.DFC()}
}

// untilFree repeats request status of link while the secondary answers
// with DFC set (IEC 60870-5-101:2003 6.2.1, figure 5: Rx[FC11, DFC = 1]
// leads back to "request status of secondary link"; figure 8: "secondary
// link busy" sends FC9 until FC11 with DFC = 0). It waits Config.Timeout
// between requests and gives up with [ErrDataFlow] after Config.Retries
// repetitions.
func untilFree(ctx context.Context, cfg Config, request func(context.Context) (Status, error)) (Status, error) {
	for attempt := 0; ; attempt++ {
		st, err := request(ctx)
		if err != nil || !st.DFC {
			return st, err
		}
		if attempt >= cfg.Retries {
			return st, fmt.Errorf("%w: still set after %d request(s) of status of link", ErrDataFlow, attempt+1)
		}
		t := time.NewTimer(cfg.Timeout)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return st, ctx.Err()
		}
	}
}
