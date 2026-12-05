// SPDX-License-Identifier: MIT

package linklane

import "testing"

// Without package link, Of finds no lane.
func TestOfDefault(t *testing.T) {
	if Of(struct{}{}) != nil {
		t.Error("Of without package link returned a lane")
	}
}
