// SPDX-License-Identifier: MIT

package sec

import "testing"

// secureDataAllocs is what one Secure Data ASDU protected by the
// controlling station and received by the controlled one allocated before
// the store and the random source moved off the Endpoint's lock (v0.12.2).
const secureDataAllocs = 23

// TestC12SecureDataAllocations: the Secure Data path allocates no more
// than before, with crypto/rand and with a configured Config.Rand: it
// neither saves nor reads random data.
func TestC12SecureDataAllocations(t *testing.T) {
	if testing.Short() || raceEnabled {
		t.Skip("allocation counts need a normal build")
	}
	for name, mod := range map[string]func(a, b *Config){
		"crypto/rand":     nil,
		"configured Rand": func(a, b *Config) { a.Rand, b.Rand = newGatedRand(), newGatedRand() },
	} {
		t.Run(name, func(t *testing.T) {
			p := newPair(t, mod)
			p.up()
			p.mustReady()
			n := testing.AllocsPerRun(200, func() {
				out, _ := p.a.e.Protect(p.now, appData)
				for _, f := range out {
					_, _, _ = p.b.e.Receive(p.now, f)
				}
			})
			if n > secureDataAllocs {
				t.Fatalf("%v allocations per Secure Data ASDU, want at most %d", n, secureDataAllocs)
			}
		})
	}
}
