// SPDX-License-Identifier: MIT

// Package logx is how the library writes its log entries: a constant message
// plus key-value fields. They go to the application's logger as structured
// fields when it implements iec60870.FieldLogger, and as one formatted line
// otherwise.
//
// The application's logger is application code. It is called on a lane
// of its own (internal/lane), never on the goroutine that logs: an entry
// is queued and the call returns, and a full lane drops the entry,
// counted (Dropped). Security entries (Security) have a lane of their own,
// with its own goroutine, bound and count (DroppedSecurity): ordinary
// entries never take its room, and an ordinary call of the logger that
// blocks does not hold them (OBS-R03 of otfabric/engineering). So the
// logger may be called on two goroutines at once, in order per kind.
// Every call of the logger is guarded: a call that does
// not return normally loses its entry, and the failure is written once
// more, with the value and the stack, through the logger's Errorf (see
// rescue). The station that logged goes on.
package logx

import (
	"context"
	"fmt"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"

	iec60870 "github.com/otfabric/go-iec60870-5"
	"github.com/otfabric/go-iec60870-5/internal/lane"
)

// Logger writes entries of one component. A nil *Logger discards everything,
// so call sites need no nil checks.
type Logger struct {
	base   iec60870.Logger
	fields *fields                // base with the component fields, when structured
	ctx    iec60870.ContextLogger // base, when context-aware
	static []any                  // component fields, for the context path
	prefix string                 // for the formatted path
	debug  func() bool
	// debugOn is what debug last said: asked when the Logger is made, on
	// the caller's goroutine, and again on the lane after each entry.
	debugOn *atomic.Bool
	// ord and sec are the lanes of ordinary and of security entries,
	// shared by the loggers With and Security derive; security says
	// which one this logger writes on.
	ord, sec *lane.Lane
	security bool
}

// SecurityLength is the number of security entries a logger holds: room
// for a burst of refusals and rejections that ordinary entries cannot
// take. A security entry follows a decision about a peer's connection or
// request, and repeated admission rejections are written as one entry
// with a count, so 256 covers a burst while it bounds the memory.
const SecurityLength = 256

// New returns a logger for a component, named "<standard>.<role>" (for
// example "iec104.client", "iec101.server"). kv are fields every entry of
// the component carries. A nil base returns nil.
func New(base iec60870.Logger, component string, kv ...any) *Logger {
	if base == nil {
		return nil
	}
	l := &Logger{base: base, prefix: strings.ReplaceAll(component, ".", " "), debugOn: &atomic.Bool{},
		ord: &lane.Lane{}, sec: &lane.Lane{Max: SecurityLength}}
	l.static = append([]any{"component", component}, kv...)
	if fl, ok := base.(iec60870.FieldLogger); ok {
		l.fields = &fields{root: fl, kv: l.static, l: l}
	}
	l.ctx, _ = base.(iec60870.ContextLogger)
	if d, ok := base.(interface{ DebugEnabled() bool }); ok {
		l.debug = d.DebugEnabled
	}
	l.debugOn.Store(l.debug == nil || l.debugEnabled())
	if len(kv) > 0 {
		l.prefix += format(kv)
	}
	return l
}

// With returns a logger that adds kv to every entry.
func (l *Logger) With(kv ...any) *Logger {
	if l == nil {
		return nil
	}
	c := *l
	c.static = append(append([]any(nil), l.static...), kv...)
	if l.fields != nil {
		c.fields = &fields{parent: l.fields, kv: snapshot(kv), l: l}
	}
	c.prefix += format(kv)
	return &c
}

// DebugEnabled reports whether a debug entry would be written. It is true
// unless the application's logger says otherwise; false when its
// DebugEnabled does not return normally. It does not call the application:
// it reports what the logger said when it was made, or after the last
// entry it wrote.
func (l *Logger) DebugEnabled() bool {
	return l != nil && l.debugOn.Load()
}

// Security returns a logger that writes on the lane of security entries:
// refusals of a request or a connection, by an authorizer, a role, an
// admission limit, an accept filter or a TLS certificate policy, and what
// binds a connection to an association.
func (l *Logger) Security() *Logger {
	if l == nil {
		return nil
	}
	c := *l
	c.security = true
	return &c
}

// Lanes returns the lanes the logger writes on, ordinary and security,
// for the station to account at its close and to flush; nil for a nil
// logger.
func (l *Logger) Lanes() []*lane.Lane {
	if l == nil {
		return nil
	}
	return []*lane.Lane{l.ord, l.sec}
}

// Dropped returns how many ordinary entries were lost: queued on a full
// lane, or their call of the application's logger did not return
// normally.
func (l *Logger) Dropped() uint64 {
	if l == nil {
		return 0
	}
	return l.ord.Dropped()
}

// DroppedSecurity returns how many security entries were lost, as
// Dropped counts ordinary ones.
func (l *Logger) DroppedSecurity() uint64 {
	if l == nil {
		return 0
	}
	return l.sec.Dropped()
}

// Flush returns a channel closed once the entries written before it, of
// both kinds, have reached the application's logger (or were dropped).
// For tests.
func (l *Logger) Flush() <-chan struct{} {
	done := make(chan struct{})
	if l == nil {
		close(done)
		return done
	}
	ord, sec := l.ord.Flush(), l.sec.Flush()
	go func() {
		<-ord
		<-sec
		close(done)
	}()
	return done
}

// put queues write for the lane, with a copy of kv: the caller may reuse a
// byte slice it logged.
func (l *Logger) put(kv []any, write func(kv []any)) {
	kv = snapshot(kv)
	target := l.ord
	if l.security {
		target = l.sec
	}
	target.Put(func() {
		write(kv)
		if l.debug != nil {
			l.debugOn.Store(l.debugEnabled())
		}
	})
}

// snapshot copies kv and the byte slices in it.
func snapshot(kv []any) []any {
	if len(kv) == 0 {
		return nil
	}
	c := make([]any, len(kv))
	for i, v := range kv {
		if b, ok := v.([]byte); ok {
			v = append([]byte(nil), b...)
		}
		c[i] = v
	}
	return c
}

func (l *Logger) debugEnabled() (on bool) {
	defer l.rescue("DebugEnabled")
	return l.debug()
}

// with returns fl.With(kv...), or nil when that does not return normally
// (or returns nil): the logger then writes formatted lines.
func (l *Logger) with(fl iec60870.FieldLogger, kv []any) (fields iec60870.FieldLogger) {
	defer l.rescue("With")
	return fl.With(kv...)
}

// fields is the application's FieldLogger with the fields of a Logger,
// made on the lane when the first entry needs it: With is application
// code too.
type fields struct {
	once   sync.Once
	root   iec60870.FieldLogger // of New
	parent *fields              // of With
	kv     []any
	l      *Logger
	fl     iec60870.FieldLogger // nil: write formatted lines
}

func (f *fields) get() iec60870.FieldLogger {
	f.once.Do(func() {
		base := f.root
		if f.parent != nil {
			base = f.parent.get()
		}
		if base != nil {
			f.fl = f.l.with(base, f.kv)
		}
	})
	return f.fl
}

// structured returns the FieldLogger to write to, nil for formatted lines.
// On the lane only.
func (l *Logger) structured() iec60870.FieldLogger {
	if l.fields == nil {
		return nil
	}
	return l.fields.get()
}

// rescue, deferred by every method that calls the application's logger,
// ends a call that did not return normally: the entry is lost, and the
// failure is written as a formatted line at error level, with the value
// and the stack, through the plain Errorf of the logger, which a logger
// that fails on one entry may still take. When that does not return
// normally either, the failure is dropped.
func (l *Logger) rescue(method string) {
	if r := recover(); r != nil {
		l.failed(method, r)
	}
}

func (l *Logger) failed(method string, r any) {
	defer func() { _ = recover() }()
	l.base.Errorf("%s", l.line("logger did not return normally",
		[]any{"method", method, "value", fmt.Sprint(r), "stack", string(debug.Stack())}))
}

// format renders fields as " key=value ...".
func format(kv []any) string {
	var sb strings.Builder
	for i := 0; i+1 < len(kv); i += 2 {
		fmt.Fprintf(&sb, " %v=%v", kv[i], kv[i+1])
	}
	return sb.String()
}

func (l *Logger) line(msg string, kv []any) string {
	return l.prefix + ": " + msg + format(kv)
}

// Debug writes a debug entry.
func (l *Logger) Debug(msg string, kv ...any) {
	if l == nil {
		return
	}
	l.put(kv, func(kv []any) {
		if fl := l.structured(); fl != nil {
			defer l.rescue("DebugKV")
			fl.DebugKV(msg, kv...)
			return
		}
		defer l.rescue("Debugf")
		l.base.Debugf("%s", l.line(msg, kv))
	})
}

// Info writes an informational entry.
func (l *Logger) Info(msg string, kv ...any) {
	if l == nil {
		return
	}
	l.put(kv, func(kv []any) {
		if fl := l.structured(); fl != nil {
			defer l.rescue("InfoKV")
			fl.InfoKV(msg, kv...)
			return
		}
		defer l.rescue("Infof")
		l.base.Infof("%s", l.line(msg, kv))
	})
}

// Warn writes a warning.
func (l *Logger) Warn(msg string, kv ...any) {
	if l == nil {
		return
	}
	l.put(kv, func(kv []any) {
		if fl := l.structured(); fl != nil {
			defer l.rescue("WarnKV")
			fl.WarnKV(msg, kv...)
			return
		}
		defer l.rescue("Warnf")
		l.base.Warnf("%s", l.line(msg, kv))
	})
}

// Error writes an error entry.
func (l *Logger) Error(msg string, kv ...any) {
	if l == nil {
		return
	}
	l.put(kv, func(kv []any) {
		if fl := l.structured(); fl != nil {
			defer l.rescue("ErrorKV")
			fl.ErrorKV(msg, kv...)
			return
		}
		defer l.rescue("Errorf")
		l.base.Errorf("%s", l.line(msg, kv))
	})
}

// DebugContext writes a debug entry that belongs to the request ctx came
// with, through the application's ContextLogger when it has one.
func (l *Logger) DebugContext(ctx context.Context, msg string, kv ...any) {
	if l == nil {
		return
	}
	if l.ctx != nil {
		c := l.ctx
		l.put(append(append([]any(nil), l.static...), kv...), func(kv []any) {
			defer l.rescue("DebugContext")
			c.DebugContext(ctx, msg, kv...)
		})
		return
	}
	l.Debug(msg, kv...)
}

// WarnContext is the warning counterpart of DebugContext.
func (l *Logger) WarnContext(ctx context.Context, msg string, kv ...any) {
	if l == nil {
		return
	}
	if l.ctx != nil {
		c := l.ctx
		l.put(append(append([]any(nil), l.static...), kv...), func(kv []any) {
			defer l.rescue("WarnContext")
			c.WarnContext(ctx, msg, kv...)
		})
		return
	}
	l.Warn(msg, kv...)
}
