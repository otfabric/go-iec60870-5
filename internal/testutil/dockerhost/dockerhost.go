// SPDX-License-Identifier: MIT

// Package dockerhost holds the listen address of the servers that the
// interop suites run on the host for clients in Docker containers. A client
// reaches the host as host.docker.internal (--add-host
// host.docker.internal:host-gateway). It holds no production code.
package dockerhost

import "runtime"

// ListenAddr is the address a server for such a client listens on, with a
// port the kernel picks.
//
// On Linux the gateway alias is the bridge address, so the server listens
// on all interfaces; Linux refuses a wildcard listener on a port that a
// listener on a specific address holds, and the other way round.
//
// Docker Desktop forwards the alias to the host's loopback. There the
// server listens on 127.0.0.1: macOS lets a wildcard listener share a port
// with a listener on 127.0.0.1 (both with SO_REUSEADDR, as Go and Docker
// Desktop set it), and the more specific one receives the connections. Any
// other process listening on 127.0.0.1 with the same port, such as another
// test's server or a port that Docker Desktop publishes for a container,
// would then take the client's connection, and the server would never see
// it. On 127.0.0.1 the kernel refuses the shared port instead.
func ListenAddr() string {
	if runtime.GOOS == "linux" {
		return "0.0.0.0:0"
	}
	return "127.0.0.1:0"
}
