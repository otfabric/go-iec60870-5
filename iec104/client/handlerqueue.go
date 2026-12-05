// SPDX-License-Identifier: MIT

package client

import (
	"sync"
	"sync/atomic"

	"github.com/otfabric/go-iec60870-5/asdu"
	"github.com/otfabric/go-iec60870-5/internal/callback"
)

// handlerQueueSize is how many ASDUs of one connection wait for the
// Handler before the dispatcher of the link waits for room.
const handlerQueueSize = 256

// handlerQueue hands the ASDUs of one link to the Handler on a goroutine of
// its own. The link's dispatcher, which also gives the requests their
// answers, matches an ASDU first and then queues it here: a slow Handler
// does not hold the answers back while there is room in the queue.
type handlerQueue struct {
	c  *Client
	ch chan *asdu.ASDU
	// parties counts the dispatcher (until finish) and the Handler's
	// goroutine (until it has handled the rest of the queue); the last to
	// arrive runs after, the end of the link.
	parties atomic.Int32
	after   func()
}

// handlerGoroutines are the goroutines that call the Handler, by id, for
// the checks of inCallback; one per link that is still delivering.
type handlerGoroutines struct {
	mu  sync.Mutex
	ids map[uint64]bool
}

func (g *handlerGoroutines) has(id uint64) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.ids[id]
}

func (g *handlerGoroutines) set(id uint64, on bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if on {
		g.ids[id] = true
	} else {
		delete(g.ids, id)
	}
}

// newHandlerQueue starts the Handler's goroutine of a link; nil without a
// Handler.
func (c *Client) newHandlerQueue() *handlerQueue {
	if c.opts.handler == nil {
		return nil
	}
	q := &handlerQueue{c: c, ch: make(chan *asdu.ASDU, handlerQueueSize)}
	q.parties.Store(2)
	started := make(chan struct{})
	c.workers.Hold() // the caller (connect) holds workers: it succeeds
	go q.run(started)
	// Registered before the link delivers anything: inCallback knows the
	// goroutine before the Handler is first called.
	<-started
	return q
}

func (q *handlerQueue) run(started chan<- struct{}) {
	c := q.c
	id := goroutineID()
	c.handlers.set(id, true)
	close(started)
	defer c.workers.Release()
	defer c.handlers.set(id, false)
	// Still registered: a state handler that the end of the link calls
	// here may call Close, which returns at once.
	defer q.arrive()
	h := c.opts.handler
	for a := range q.ch {
		if c.quiet.Load() {
			continue // closed from inside a callback: what is left is discarded
		}
		callback.Exited(func() {
			if err := c.running.Call(c.log, "Handler", func() { h.HandleASDU(a) }); err != nil {
				c.stop(err)
			}
		}, func() {
			// runtime.Goexit: the client stops, and what is queued or still
			// comes until the end of the link is discarded here, so that
			// the dispatcher never waits for room.
			c.stop(c.exited("Handler"))
			for range q.ch {
			}
		})
	}
}

// put queues a for the Handler, waiting while the queue is full. It runs
// on the link's dispatcher.
func (q *handlerQueue) put(a *asdu.ASDU) {
	if q != nil {
		q.ch <- a
	}
}

// finish runs after once the Handler has been given everything queued:
// on the dispatcher when it has, or on the Handler's goroutine when it has
// handled the rest. It is the dispatcher's last call for the link, and it
// does not wait. A nil q runs after at once.
func (q *handlerQueue) finish(after func()) {
	if q == nil {
		after()
		return
	}
	q.after = after
	close(q.ch)
	q.arrive()
}

// arrive counts one party; the last one runs after.
func (q *handlerQueue) arrive() {
	if q.parties.Add(-1) == 0 {
		q.after()
	}
}
