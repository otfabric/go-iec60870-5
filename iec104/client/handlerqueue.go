// SPDX-License-Identifier: MIT

package client

import (
	"sync"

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
	c    *Client
	ch   chan *asdu.ASDU
	done chan struct{}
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
	q := &handlerQueue{c: c, ch: make(chan *asdu.ASDU, handlerQueueSize), done: make(chan struct{})}
	started := make(chan struct{})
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
	defer close(q.done)
	defer c.handlers.set(id, false)
	h := c.opts.handler
	for a := range q.ch {
		if c.quiet.Load() {
			continue // closed from inside a callback: what is left is discarded
		}
		if err := callback.Call(c.log, "Handler", func() { h.HandleASDU(a) }); err != nil {
			c.stop(err)
		}
	}
}

// put queues a for the Handler, waiting while the queue is full. It runs
// on the link's dispatcher.
func (q *handlerQueue) put(a *asdu.ASDU) {
	if q != nil {
		q.ch <- a
	}
}

// finish returns when the Handler has been given everything queued and its
// goroutine has ended. It is the dispatcher's last call for the link.
func (q *handlerQueue) finish() {
	if q != nil {
		close(q.ch)
		<-q.done
	}
}
