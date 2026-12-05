// SPDX-License-Identifier: MIT

package server

// FlushObservations waits until the Metrics calls and log entries the
// server queued before it have been made (tests of package server_test).
func FlushObservations(s *Server) {
	<-s.obs.Flush()
	<-s.log.Flush()
}
