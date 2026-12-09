// SPDX-License-Identifier: MIT

package server

import (
	"testing"
	"time"

	"github.com/otfabric/go-iec60870-5/iec102"
)

func TestTrimTotalsKeepsTheNewestPeriods(t *testing.T) {
	s := NewStore()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for h := 1; h <= 5; h++ {
		s.AddPeriod(11, iec102.IntegratedTotals{T: iec102.M_IT_TK_2, Totals: []iec102.IntegratedTotal{{Addr: 1, Value: uint32(h)}},
			Time: iec102.TimeAOf(base.Add(time.Duration(h)*time.Hour), nil)})
	}
	if n := s.TrimTotals(11, 2); n != 3 {
		t.Fatalf("dropped %d, want 3", n)
	}
	got, cause := s.selectTotals(11, iec102.Read{T: iec102.C_CI_NN_2})
	if cause != 0 || len(got) != 1 || got[0].Totals[0].Value != 4 {
		t.Fatalf("the oldest period left: %+v (cause %v), want the one of value 4", got, cause)
	}
	if n := s.TrimTotals(11, 5); n != 0 {
		t.Errorf("dropped %d from a record within its bound", n)
	}
	if n := s.TrimTotals(12, 1); n != 0 {
		t.Errorf("dropped %d from a record the store does not hold", n)
	}
	if n := s.TrimTotals(11, -1); n != 2 {
		t.Errorf("a negative bound dropped %d, want 2", n)
	}
}

func TestTrimPointsKeepsTheNewest(t *testing.T) {
	s := NewStore()
	for a := uint8(1); a <= 4; a++ {
		s.AddSinglePoints(52, iec102.SinglePoint{Addr: a, On: true})
	}
	if n := s.TrimPoints(52, 1); n != 3 {
		t.Fatalf("dropped %d, want 3", n)
	}
	s.mu.Lock()
	left := s.points[52]
	s.mu.Unlock()
	if len(left) != 1 || left[0].Addr != 4 {
		t.Fatalf("left %+v, want the newest (address 4)", left)
	}
	if n := s.TrimPoints(52, 0); n != 1 {
		t.Errorf("dropped %d, want 1", n)
	}
	if n := s.TrimPoints(53, 3); n != 0 {
		t.Errorf("dropped %d from a record the store does not hold", n)
	}
}
