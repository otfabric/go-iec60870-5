// SPDX-License-Identifier: MIT

package sec

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"
	"github.com/otfabric/go-iec60870-5/internal/callback"
)

// Random data from a configured Config.Rand.
//
// Config.Rand is application code: the Endpoint never reads it while it
// holds its lock. It keeps a small pool of random data, filled by one read
// at a time on a goroutine of its own (a fill), and the key management
// takes what it needs from the pool under the lock. A fill starts when the
// pool runs low, after a call releases the lock. A call that may need
// random data while the pool is low waits for the fill in progress, before
// taking the lock and at most Settings.RandTimeout from the fill's start;
// it never waits for a fill that has passed that bound. A fill that
// returns after the bound is stale: its data is discarded and counted. A
// fill that fails (an error, a short read, a panic or runtime.Goexit) adds
// nothing and is reported (RANDOM_SOURCE_ERR); the next fill starts no
// sooner than RandTimeout later. When the pool does not hold what an
// operation needs, the operation fails closed: a message that needs a
// random answer is discarded with ErrRandomSource, a procedure that needs
// random data to start fails and is retried later. The Endpoint never
// falls back to crypto/rand for a configured Rand.
//
// Without Config.Rand the Endpoint reads crypto/rand directly, which
// neither blocks nor fails (crypto/rand.Read, Go 1.24 and later).

const (
	// DefaultRandTimeout is the default of [Settings.RandTimeout].
	DefaultRandTimeout = time.Second

	// randPool is how much random data a fill reads.
	randPool = 256
	// randLow is the most one call takes from the pool (64 octets of
	// session keys and a 32-octet challenge, with room): below it the
	// pool is refilled.
	randLow = 128
)

// ErrRandomSource reports that a key management message was discarded, or
// a procedure failed, because Config.Rand had not provided random data in
// time or had failed.
var ErrRandomSource = errors.New("sec: no random data from the random source")

// errRandExited is the outcome of a Config.Rand read that ended its
// goroutine (runtime.Goexit).
var errRandExited = errors.New("sec: Config.Rand ended its goroutine")

// randFill is one read of Config.Rand. finished and abandoned are under
// the Endpoint's mu.
type randFill struct {
	deadline            time.Time
	done                chan struct{}
	finished, abandoned bool
}

// randRoot is the Endpoint that keeps the pool: a candidate (bind.go) uses
// its parent's.
func (e *Endpoint) randRoot() *Endpoint {
	if e.parent != nil {
		return e.parent
	}
	return e
}

// random returns n octets of random data, or ErrRandomSource when a
// configured Config.Rand has not provided them. The caller holds e.mu (the
// parent's, for a candidate).
func (e *Endpoint) random(n int) ([]byte, error) {
	r := e.randRoot()
	if r.cfg.Rand == nil {
		return readRand(make([]byte, n))
	}
	if len(r.pool) < n {
		return nil, fmt.Errorf("%w: %d octets wanted, %d available", ErrRandomSource, n, len(r.pool))
	}
	b := make([]byte, n)
	copy(b, r.pool[:n])
	clear(r.pool[:n])
	r.pool = r.pool[n:]
	r.poolLen.Store(int32(len(r.pool)))
	return b, nil
}

// randomFailed discards a message whose answer needs random data that is
// not available.
func (e *Endpoint) randomFailed(err error) ([]byte, error) {
	e.inc(StatDiscardedMessages, nil)
	return nil, err
}

// readRand is crypto/rand.Read with the error the configured path uses.
func readRand(b []byte) ([]byte, error) {
	if _, err := rand.Read(b); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrRandomSource, err)
	}
	return b, nil
}

// startFill starts a fill when the pool is low, no fill runs and the last
// failure is long enough ago, and returns the fill that runs, nil when
// none does or the one that runs has passed its bound. The caller holds
// e.mu.
func (e *Endpoint) startFill() *randFill {
	if e.cfg.Rand == nil || e.parent != nil {
		return nil
	}
	if f := e.filling; f != nil {
		if f.abandoned || !time.Now().Before(f.deadline) {
			return nil
		}
		return f
	}
	if len(e.pool) >= randLow || time.Now().Before(e.randRetry) {
		return nil
	}
	f := &randFill{deadline: time.Now().Add(e.cfg.Settings.RandTimeout), done: make(chan struct{})}
	e.filling = f
	go e.runFill(f)
	return f
}

// runFill reads Config.Rand for f and settles it.
func (e *Endpoint) runFill(f *randFill) {
	buf := make([]byte, randPool)
	var err error
	normal := false
	defer func() {
		if !normal {
			err = errRandExited
		}
		e.mu.Lock()
		f.finished = true
		e.filling = nil
		// Stale: a caller stopped waiting for it, or it returned at or
		// after its bound.
		stale := f.abandoned || !time.Now().Before(f.deadline)
		if f.abandoned {
			e.randAbandoned--
		}
		switch {
		case err != nil:
			clear(buf)
			e.randRetry = time.Now().Add(e.cfg.Settings.RandTimeout)
			e.events = append(e.events, Event{Stat: NumStats, Mnemonic: "RANDOM_SOURCE_ERR", Severity: Alarm,
				Err: fmt.Errorf("%w: %w", ErrRandomSource, err)})
		case stale:
			clear(buf)
			e.randDiscarded++
		default:
			e.pool = append(e.pool, buf...)
			clear(buf)
			e.poolLen.Store(int32(len(e.pool)))
		}
		e.unlock()
		close(f.done)
	}()
	if cerr := callback.Call(e.log, "sec.Config.Rand", func() { _, err = io.ReadFull(e.cfg.Rand, buf) }); cerr != nil {
		err = cerr
	}
	normal = true
}

// prepareRandom waits, before the caller takes e.mu, for random data a
// call may need: while the pool is low it starts a fill and waits for the
// fill that runs until that fill's bound. It never waits for a fill past
// its bound, and does nothing without a configured Config.Rand.
func (e *Endpoint) prepareRandom() {
	r := e.randRoot()
	if r.cfg.Rand == nil || r.poolLen.Load() >= randLow {
		return
	}
	r.mu.Lock()
	f := r.startFill()
	r.mu.Unlock()
	if f == nil {
		return
	}
	t := time.NewTimer(time.Until(f.deadline))
	select {
	case <-f.done:
	case <-t.C:
		r.mu.Lock()
		if !f.finished && !f.abandoned {
			f.abandoned = true
			r.randAbandoned++
		}
		r.mu.Unlock()
	}
	t.Stop()
}

// mayNeedRandom reports whether a received ASDU may need random data for
// its answer: key management messages do, Secure Data does not, so that
// data never waits for the random source.
func mayNeedRandom(raw []byte) bool {
	return len(raw) > 0 && asdu.TypeID(raw[0]).IsSecurity() && asdu.TypeID(raw[0]) != asdu.S_SD_NA_1
}
