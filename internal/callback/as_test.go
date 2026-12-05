// SPDX-License-Identifier: MIT

package callback

import (
	"errors"
	"fmt"
	"testing"

	"github.com/otfabric/go-iec60870-5/internal/logx"
)

type target struct{ v int }

func (t *target) Error() string { return fmt.Sprint("target ", t.v) }

// cycle unwraps to itself.
type cycle struct{}

func (c *cycle) Error() string { return "cycle" }
func (c *cycle) Unwrap() error { return c }

// leaf unwraps to nil.
type leaf struct{}

func (leaf) Error() string { return "leaf" }
func (leaf) Unwrap() error { return nil }

// panicky panics when unwrapped or asked.
type panicky struct{ as bool }

func (p panicky) Error() string { return "panicky" }
func (p panicky) Unwrap() error {
	if !p.as {
		panic("unwrap broke")
	}
	return nil
}
func (p panicky) As(any) bool {
	if p.as {
		panic("as broke")
	}
	return false
}

// asTarget answers As with a target of its own.
type asTarget struct{}

func (asTarget) Error() string { return "as target" }
func (asTarget) As(x any) bool {
	if p, ok := x.(**target); ok {
		*p = &target{v: 7}
		return true
	}
	return false
}

// As finds what errors.As finds in a finite tree, ends a cycle, and
// reports no match for an error whose methods panic.
func TestAs(t *testing.T) {
	log := logx.New(nil, "test")
	want := &target{v: 1}
	for _, tc := range []struct {
		name string
		err  error
		want *target
	}{
		{"nil", nil, nil},
		{"itself", want, want},
		{"wrapped", fmt.Errorf("a: %w", fmt.Errorf("b: %w", want)), want},
		{"joined", errors.Join(errors.New("x"), fmt.Errorf("y: %w", want)), want},
		{"joined without", errors.Join(errors.New("x"), errors.New("y")), nil},
		{"As method", fmt.Errorf("a: %w", asTarget{}), &target{v: 7}},
		{"none", errors.New("plain"), nil},
		{"unwraps to nil", fmt.Errorf("a: %w", leaf{}), nil},
		{"cycle", fmt.Errorf("a: %w", &cycle{}), nil},
		{"cycle in a join", errors.Join(&cycle{}, want), nil},
		{"Unwrap panics", fmt.Errorf("a: %w", panicky{}), nil},
		{"As panics", panicky{as: true}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := As[*target](log, "test error", tc.err)
			if ok != (tc.want != nil) || (ok && got.v != tc.want.v) {
				t.Fatalf("As = %v, %v; want %v", got, ok, tc.want)
			}
		})
	}
}
