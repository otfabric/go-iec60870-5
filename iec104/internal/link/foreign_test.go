// SPDX-License-Identifier: MIT

package link

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	iec60870 "github.com/otfabric/go-iec60870-5"
	"github.com/otfabric/go-iec60870-5/iec104/apci"
	"github.com/otfabric/go-iec60870-5/internal/logx"
)

// foreign is a Security whose association another connection carries.
type foreign struct{ answering }

func (*foreign) Owns(any) bool { return false }

// securityEntries is a Logger that sends every entry of the security lane
// it is given to entries.
type securityEntries struct {
	iec60870.Logger
	entries chan string
}

func (l securityEntries) DebugEnabled() bool { return true }
func (l securityEntries) Debugf(f string, a ...any) {
	l.entries <- fmt.Sprintf(f, a...)
}

// An ASDU received on a connection that does not carry the association is
// dropped before the security sees it, with a security entry.
func TestASDUOfAnotherConnectionsAssociation(t *testing.T) {
	sec := &foreign{}
	log := securityEntries{Logger: iec60870.NopLogger(), entries: make(chan string, 16)}
	_, p, rec := setupConfig(t, Controlled, fastParams(), func(c *Config) {
		c.Security = sec
		c.NotReady = errors.New("not ready")
		c.Log = logx.New(log, "test")
	})
	p.send(apci.NewU(apci.StartDTAct))
	p.expectU(apci.StartDTCon)
	p.send(apci.NewI(0, 0, []byte{0x2d, 0x01, 0x06, 0x00, 0x01, 0x00, 0x01, 0x00, 0x00, 0x01}))
	for {
		select {
		case e := <-log.entries:
			if !strings.Contains(e, "dropping ASDU: the association is carried by another connection") {
				continue
			}
			if n := sec.received.Load(); n != 0 {
				t.Errorf("the security received %d ASDUs, want 0", n)
			}
			rec.mu.Lock()
			n := len(rec.asdus)
			rec.mu.Unlock()
			if n != 0 {
				t.Errorf("%d ASDUs delivered, want 0", n)
			}
			return
		case <-time.After(10 * time.Second):
			t.Fatal("no security entry for the ASDU")
		}
	}
}
