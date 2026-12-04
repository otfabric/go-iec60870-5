// SPDX-License-Identifier: MIT

package dockerhost

import (
	"net"
	"strconv"
	"testing"
)

// A listener on ListenAddr cannot take a port that a listener on 127.0.0.1
// holds, so a client of the gateway alias always reaches it.
func TestListenAddrDoesNotShareLoopbackPort(t *testing.T) {
	other, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Close() }()
	port := other.Addr().(*net.TCPAddr).Port

	host, _, err := net.SplitHostPort(ListenAddr())
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	if err == nil {
		_ = ln.Close()
		t.Fatalf("listening on %s shares port %d with a listener on 127.0.0.1", host, port)
	}
}
