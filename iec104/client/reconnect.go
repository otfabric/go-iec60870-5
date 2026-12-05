// SPDX-License-Identifier: MIT

package client

import (
	"context"
	"time"

	iec104 "github.com/otfabric/go-iec60870-5/iec104"
)

// reconnected ends the waits of awaitReconnect: the connection is back,
// or the client stopped re-establishing it. The caller holds c.mu.
func (c *Client) reconnected() {
	if c.back != nil {
		close(c.back)
		c.back = nil
	}
}

// reconnectLoop re-establishes a lost connection with exponential backoff
// and equal jitter. It runs until a connection is established or the client
// is closed. The caller has set c.dialing and taken its hold on
// c.workers.
func (c *Client) reconnectLoop() {
	defer c.workers.Release()

	delay := c.opts.reconnect.MinDelay
	timer := time.NewTimer(c.opts.jitter(delay))
	defer timer.Stop()
	for {
		select {
		case <-c.closeCh:
		case <-timer.C:
		}

		var err error
		if !c.isClosed() {
			if err = c.connectOrExit(context.Background(), true); err == nil {
				return
			}
		}
		if c.isClosed() {
			c.mu.Lock()
			c.dialing = false
			c.phase = PhaseIdle
			c.reconnected()
			c.mu.Unlock()
			c.setState(context.Background(), iec104.StateDisconnected, c.failure())
			return
		}
		// Still connecting: report the failed attempt.
		c.setPhase(PhaseWaiting)
		c.setState(context.Background(), iec104.StateConnecting, err)
		delay = min(delay*2, c.opts.reconnect.MaxDelay)
		pause := c.opts.jitter(delay)
		c.log.Warn("reconnect failed", "retry_in", pause.String(), "error", err)
		timer.Reset(pause)
	}
}
