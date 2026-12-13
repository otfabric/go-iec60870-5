// SPDX-License-Identifier: MIT

// Package callback is how the stations call application code at the
// library boundary. [Call] runs a callback and turns one that does not
// return normally into an error, logged with its stack, so that the
// station that called it stops on its own and the process goes on.
// [Goroutine] tells the goroutine a call comes from, so that a station
// recognises a call made from inside one of its own callbacks.
package callback

import (
	"bytes"
	"fmt"
	"runtime"
	"runtime/debug"
	"strconv"

	"github.com/otfabric/go-iec60870-5/internal/logx"
)

// Goroutine returns the id of the calling goroutine, from the header of its
// stack trace: the runtime has no other way to tell. It is never 0 for a
// running goroutine.
func Goroutine() uint64 {
	var buf [64]byte
	b := buf[:runtime.Stack(buf[:], false)]
	b = bytes.TrimPrefix(b, []byte("goroutine "))
	if i := bytes.IndexByte(b, ' '); i > 0 {
		if id, err := strconv.ParseUint(string(b[:i]), 10, 64); err == nil {
			return id
		}
	}
	return 0
}

// Call runs f, the application callback name. It returns nil when f returns
// normally. Otherwise it logs the failure with the stack of the goroutine
// at that moment and returns an error that names the callback and the
// value it ended with; the caller then stops the station.
func Call(log *logx.Logger, name string, f func()) error {
	fail := Contain(name, f)
	if fail == nil {
		return nil
	}
	fail.Log(log)
	return fail.Err()
}

// Failure is a callback that did not return normally: its name, the value
// it ended with and the stack of its goroutine at that moment.
type Failure struct {
	Name, Value, Stack string
}

// Log writes the entry [Call] writes for the failure.
func (f *Failure) Log(log *logx.Logger) {
	log.Error("callback did not return normally", "callback", f.Name, "value", f.Value, "stack", f.Stack)
}

// Err is the error [Call] returns for the failure.
func (f *Failure) Err() error {
	return fmt.Errorf("%s did not return normally: %s", f.Name, f.Value)
}

// Contain is [Call] without the log entry: it returns nil when f returns
// normally, or the failure, for the caller to log elsewhere. A goroutine
// that delivers security facts uses it so that it never calls the Logger
// itself (OBS-R03 of otfabric/engineering policy 1.11): a Logger that
// blocks cannot hold the facts after it.
func Contain(name string, f func()) (fail *Failure) {
	normal := false
	defer func() {
		if normal {
			return
		}
		// recover returns nil only while runtime.Goexit ends the goroutine,
		// which nothing can stop.
		if r := recover(); r != nil {
			fail = &Failure{Name: name, Value: fmt.Sprint(r), Stack: string(debug.Stack())}
		}
	}()
	f()
	normal = true
	return nil
}

// Exited runs f and, when f ends the goroutine instead of returning
// (runtime.Goexit, which nothing can stop), runs exited before the
// goroutine ends, so that the caller can put back what it holds and stop
// the station. f is normally [Call], which turns a panic into an error,
// so exited runs only for runtime.Goexit.
func Exited(f func(), exited func()) {
	normal := false
	defer func() {
		if !normal {
			exited()
		}
	}()
	f()
	normal = true
}
