// SPDX-License-Identifier: MIT

package server

import (
	"net"
	"net/netip"
)

// sourceBitsIPv6 is the prefix length by which IPv6 addresses are grouped
// into one source: a /64 is the smallest prefix commonly assigned to one
// host or one link, and a host may pick any address within it.
const sourceBitsIPv6 = 64

// sourceOf is the source a remote address is counted against for a
// per-address share ([WithMaxPendingPerAddress], the calls of the security
// endpoint factory): an IPv4 address, also one mapped
// into IPv6, as a /32 of its own, and an IPv6 address by its /64 prefix
// (without its zone). An address that is not an IP address and port has
// none: ok is false.
func sourceOf(a net.Addr) (src netip.Prefix, ok bool) {
	var ap netip.AddrPort
	switch a := a.(type) {
	case nil:
		return netip.Prefix{}, false
	case *net.TCPAddr:
		ap = a.AddrPort()
	default:
		var err error
		if ap, err = netip.ParseAddrPort(a.String()); err != nil {
			return netip.Prefix{}, false
		}
	}
	ip := ap.Addr().Unmap()
	if !ip.IsValid() {
		return netip.Prefix{}, false
	}
	bits := ip.BitLen()
	if ip.Is6() {
		bits = sourceBitsIPv6
	}
	// Prefix fails only for a length beyond the address's, which bits is
	// not; it drops an IPv6 zone.
	src, _ = ip.Prefix(bits)
	return src, true
}

// shareDivisor is how many sources it takes, at the default share, to fill
// the bound of the connections without a session.
const shareDivisor = 8

// defaultPerAddress is the default of [WithMaxPendingPerAddress]: one
// eighth of the smaller bound, at least one.
func defaultPerAddress(maxPending, maxSessions int) int {
	bound := maxPending
	if maxSessions > 0 {
		bound = min(bound, maxSessions)
	}
	return max(1, bound/shareDivisor)
}
