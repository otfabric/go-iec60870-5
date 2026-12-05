// SPDX-License-Identifier: MIT

package logx

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	iec60870 "github.com/otfabric/go-iec60870-5"
)

// holdLogger holds every entry whose text contains hold until release,
// and records the others.
type holdLogger struct {
	iec60870.Logger
	hold    string
	release chan struct{}
	mu      sync.Mutex
	got     []string
}

func (h *holdLogger) Warnf(f string, a ...any) {
	msg := fmt.Sprintf(f, a...)
	if strings.Contains(msg, h.hold) {
		<-h.release
		return
	}
	h.mu.Lock()
	h.got = append(h.got, msg)
	h.mu.Unlock()
}

func (h *holdLogger) wrote(s string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, m := range h.got {
		if strings.Contains(m, s) {
			return true
		}
	}
	return false
}

// Security entries have a lane of their own: one is written while an
// ordinary entry is held, and the other way round; each lane drops and
// counts past its own bound. A nil logger has neither.
func TestSecurityLane(t *testing.T) {
	var none *Logger
	if none.Security() != nil || none.Lanes() != nil || none.DroppedSecurity() != 0 {
		t.Error("a nil logger has a security lane")
	}
	for _, held := range []string{"ordinary", "security"} {
		t.Run(held, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := &holdLogger{Logger: iec60870.NopLogger(), hold: "held", release: make(chan struct{})}
				l := New(h, "iec104.server").With("session", 1)
				heldOn, other := l, l.Security()
				if held == "security" {
					heldOn, other = l.Security(), l
				}
				heldOn.Warn("held")
				synctest.Wait()
				limit := 1024
				if held == "security" {
					limit = SecurityLength
				}
				for range limit + 3 {
					heldOn.Warn("queued")
				}
				other.Warn("passes")
				synctest.Wait()
				if !h.wrote("passes") {
					t.Errorf("the %s entry was not written while the other lane is held", held)
				}
				ord, sec := l.Dropped(), l.DroppedSecurity()
				if held == "security" {
					ord, sec = sec, ord
				}
				if ord != 3 || sec != 0 {
					t.Errorf("dropped on the held lane %d, on the other %d; want 3 and 0", ord, sec)
				}
				close(h.release)
				<-l.Flush()
				if !h.wrote("queued") {
					t.Error("the queued entries were not written after the release")
				}
			})
		})
	}
}
