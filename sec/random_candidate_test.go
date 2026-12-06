// SPDX-License-Identifier: MIT

package sec

import (
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

// The random data of a configured Config.Rand belongs to the connection
// that carries the association: connections that have not authenticated
// (candidates) take their challenge data from crypto/rand and start no
// read of Config.Rand.

// fillPool gives e a full pool, as one read of its random source would.
func fillPool(e *Endpoint) {
	e.mu.Lock()
	e.pool = make([]byte, randPool)
	for i := range e.pool {
		e.pool[i] = byte(i + 1)
	}
	e.poolLen.Store(randPool)
	e.mu.Unlock()
}

// TestCandidateSessionRequestsLeaveTheAssociationsRandomData: while a read
// of a slow Config.Rand runs, Session Requests on eight connections that
// have not authenticated are answered without taking from the pool or
// waiting for the read, and the connection that carries the association
// still answers its own Session Request.
func TestCandidateSessionRequestsLeaveTheAssociationsRandomData(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newGatedRand()
		p, _ := randPair(t, r, time.Second)
		p.up()
		p.mustReady()
		sq := p.a.e.Up(p.now) // a Session Key Change starts: its Session Request
		if len(sq) != 1 {
			t.Fatalf("%d messages, want the Session Request", len(sq))
		}
		fillPool(p.b.e)
		gate, _ := r.holdNext() // the next read is slow
		defer close(gate)
		reads := r.count()
		start := time.Now()
		for range 8 {
			res := make(chan error, 1)
			go func() {
				_, out, bound, err := p.b.e.receiveAs(new(int), p.now, sq[0], nil)
				if err == nil && (bound || len(out) != 1) {
					err = errors.New("no Session Response")
				}
				res <- err
			}()
			if err := <-res; err != nil {
				t.Fatalf("a candidate's Session Request: %v", err)
			}
		}
		waited := time.Since(start)
		_, out, err := p.b.e.Receive(p.now, sq[0])
		if err != nil || len(out) != 1 {
			t.Fatalf("the association's own Session Request: %d messages, %v", len(out), err)
		}
		if waited != 0 {
			t.Fatalf("the candidates waited %v for the random source", waited)
		}
		if n := r.count() - reads; n != 0 {
			t.Fatalf("%d reads of the random source", n)
		}
	})
}

// TestMessageForAnEndpointWithoutAConnectionReadsNoRandomSource: an
// Endpoint that no connection carries (as a factory makes one for an AIM
// that nothing has authenticated) reads nothing of Config.Rand for what a
// connection that has not authenticated sends it.
func TestMessageForAnEndpointWithoutAConnectionReadsNoRandomSource(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newGatedRand()
		p, _ := randPair(t, r, time.Second)
		p.up()
		p.mustReady()
		sq := p.a.e.Up(p.now)

		_, cb := configs()
		cb.Rand, cb.IgnoreValidity = r, true
		fresh, err := New(cb)
		if err != nil {
			t.Fatal(err)
		}
		reads := r.count()
		start := time.Now()
		if _, _, bound, _ := fresh.receiveAs(new(int), p.now, sq[0], nil); bound {
			t.Fatal("bound without an association")
		}
		synctest.Wait()
		if n := r.count() - reads; n != 0 || time.Since(start) != 0 {
			t.Fatalf("%d reads of the random source, waited %v", n, time.Since(start))
		}
	})
}
