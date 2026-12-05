// SPDX-License-Identifier: MIT

package client

// FlushObservations waits until the Metrics calls and log entries the
// client queued before it have been made (tests of package client_test).
func FlushObservations(c *Client) {
	<-c.obs.Flush()
	<-c.log.Flush()
}
