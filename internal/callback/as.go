// SPDX-License-Identifier: MIT

package callback

import "github.com/otfabric/go-iec60870-5/internal/logx"

// maxErrorTree is how many errors of an application's error tree [As]
// looks at: an Unwrap cycle ends there.
const maxErrorTree = 64

// As is errors.As for an error the application returned, whose Unwrap,
// As and type methods are application code: it looks at no more than
// maxErrorTree errors of the tree, so that a cycle ends, and runs inside
// [Call], so that a panic is logged and reports no match. The station
// then takes the safe reading (no match).
func As[T error](log *logx.Logger, name string, err error) (t T, ok bool) {
	if err == nil {
		return t, false
	}
	n := 0
	if Call(log, name, func() { t, ok = as[T](err, &n) }) != nil {
		var zero T
		return zero, false
	}
	return t, ok
}

// as walks err's tree depth first, as errors.As does, counting each error
// it looks at in n.
func as[T error](err error, n *int) (T, bool) {
	var zero T
	for err != nil {
		if *n++; *n > maxErrorTree {
			return zero, false
		}
		if t, ok := err.(T); ok {
			return t, true
		}
		if x, ok := err.(interface{ As(any) bool }); ok {
			var t T
			if x.As(&t) {
				return t, true
			}
		}
		switch u := err.(type) {
		case interface{ Unwrap() error }:
			err = u.Unwrap()
		case interface{ Unwrap() []error }:
			for _, e := range u.Unwrap() {
				if t, ok := as[T](e, n); ok {
					return t, true
				}
			}
			return zero, false
		default:
			return zero, false
		}
	}
	return zero, false
}
