// SPDX-License-Identifier: MIT

package leakcheck

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	iec60870 "github.com/otfabric/go-iec60870-5"
)

// Snapshot is the set of goroutines running when it was taken, for
// [Abandoned]. Take it before the code under test starts anything.
type Snapshot map[string]bool

// Take records the goroutines running now.
func Take() Snapshot {
	s := Snapshot{}
	for _, g := range snapshot() {
		s[g.id] = true
	}
	return s
}

// innermost returns the innermost frame of this module on stack: its
// function and its file:line.
func innermost(stack string) (fn, file string) {
	lines := strings.Split(stack, "\n")
	for i := 1; i+1 < len(lines); i += 2 {
		if strings.HasPrefix(lines[i], module) {
			return lines[i], strings.TrimSpace(lines[i+1])
		}
	}
	return "", ""
}

// application reports whether the goroutine of stack is executing
// application code: its innermost frame of this module is in a test file,
// which is the application in these tests. A goroutine of the library that
// merely called the application earlier, or waits to call it again, is
// not.
func application(stack string) bool {
	fn, file := innermost(stack)
	file, _, _ = strings.Cut(file, " ")
	file = file[:max(0, strings.LastIndexByte(file, ':'))]
	if strings.HasPrefix(fn, self) || path.Dir(file) == dir {
		// Held.Enter, called by a callback of the test; inlined into the
		// test, it is named after the test's function but keeps its file.
		return true
	}
	return strings.HasSuffix(file, "_test.go")
}

// dir is the directory of this package's files, as stacks show it.
var dir = func() string {
	_, file, _, _ := runtime.Caller(0)
	return path.Dir(file)
}()

// Abandoned fails t unless exactly n goroutines of this module started
// since before are left, other than the caller, and each of them is
// executing application code (an abandoned callback). Every other
// goroutine left is a library worker, which is always a failure
// (otfabric/engineering standards/lifecycle.md, "Leaked workers and
// abandoned callbacks"). Call it once the goroutines have settled: after
// synctest.Wait in a bubble.
func Abandoned(t testing.TB, before Snapshot, n int) {
	t.Helper()
	var left []string
	me := current()
	for _, g := range snapshot() {
		if !before[g.id] && g.id != me && strings.Contains(g.stack, module) {
			left = append(left, g.stack)
		}
	}
	var workers []string
	for _, g := range left {
		if !application(g) {
			workers = append(workers, g)
		}
	}
	if len(workers) > 0 {
		t.Errorf("%d library goroutines left (no library worker may remain):\n\n%s", len(workers), strings.Join(workers, "\n\n"))
	}
	if len(left)-len(workers) != n {
		t.Errorf("%d goroutines in application code left, want %d:\n\n%s", len(left)-len(workers), n, strings.Join(left, "\n\n"))
	}
}

// current returns the ID of the calling goroutine.
func current() string {
	buf := make([]byte, 64)
	buf = buf[:runtime.Stack(buf, false)]
	f := strings.Fields(string(buf)) // "goroutine 18 [running]:"
	if len(f) < 2 {
		return ""
	}
	return f[1]
}

// Bubble runs f in a testing/synctest bubble under a watchdog on real
// time: a goroutine blocked on a mutex stops fake time and with it every
// bound inside the bubble, so after limit the watchdog ends the binary
// with every goroutine's stack instead of letting it hang.
func Bubble(t *testing.T, limit time.Duration, f func(t *testing.T)) {
	t.Helper()
	dog := time.AfterFunc(limit, func() {
		buf := make([]byte, 1<<22)
		buf = buf[:runtime.Stack(buf, true)]
		fmt.Fprintf(os.Stderr, "watchdog: %s did not finish within %v\n\n%s\n", t.Name(), limit, buf)
		os.Exit(2)
	})
	defer dog.Stop()
	synctest.Test(t, f)
}

// Station is what the C11 scenario closes. When it has a method
// Done() <-chan struct{}, the scenario checks that it is closed at the end.
type Station interface {
	Shutdown(ctx context.Context) error
	Close() error
	Abandoned() int
	AbandonedTotal() uint64
}

// C11 ways to close while a callback is held.
const (
	// ByShutdown is Shutdown from the test, with a context that has
	// ended.
	ByShutdown = "Shutdown"
	// ByClose is Close from the test, which waits for the held callback
	// at most iec60870.DefaultDrainTimeout.
	ByClose = "Close"
	// FromCallback is Close from the held callback, before it blocks.
	FromCallback = "Close from the callback"
	// FromOther is Close from another callback of the station while
	// the held one blocks: Held.Other makes one call it.
	FromOther = "Close from another callback"
)

// Held is the callback that the C11 scenario (concurrency.md, C11) holds:
// the test calls Enter from it, once, and Run from the test.
type Held struct {
	// Other, for FromOther, makes another callback of the station call
	// Close, and returns once it has.
	Other func()

	t       *testing.T
	how     string
	once    sync.Once
	set     sync.Once
	x       Station
	ready   chan struct{} // x is set
	entered chan struct{}
	release chan struct{}
}

// NewHeld returns the held callback of a C11 scenario that closes how
// ([ByShutdown] or [FromCallback]).
func NewHeld(t *testing.T, how string) *Held {
	return &Held{t: t, how: how, ready: make(chan struct{}), entered: make(chan struct{}), release: make(chan struct{})}
}

// SetStation sets the station that Enter closes with FromCallback, when the
// callback can be called before Run.
func (h *Held) SetStation(x Station) {
	h.set.Do(func() {
		h.x = x
		close(h.ready)
	})
}

// Enter is called by the callback: the first call holds it until the test
// releases it; with FromCallback it calls Close first. Later calls return.
func (h *Held) Enter() {
	h.once.Do(func() {
		<-h.ready
		if h.how == FromCallback {
			if err := h.x.Close(); err != nil {
				h.t.Errorf("Close from the callback: %v", err)
			}
		}
		close(h.entered)
		<-h.release
	})
}

// Run runs the rest of the scenario in a testing/synctest bubble. before
// was taken before x and its peer were made. Once the callback is held:
// with ByShutdown, Shutdown with an ended context must return an
// iec60870.ShutdownError that counts one callback; with ByClose, Close
// must return one after iec60870.DefaultDrainTimeout of the bubble's fake
// time, and x must count the callback as abandoned until its release (with
// FromCallback the callback has called Close already). Then peer closes what the test made
// besides x. Once the bubble has settled exactly one goroutine may be
// left, the held callback's; after its release none. Close must then
// return nil at once, and x.Done, if x has it, must be closed.
func (h *Held) Run(before Snapshot, x Station, peer func()) {
	t := h.t
	t.Helper()
	h.SetStation(x)
	<-h.entered
	if h.how == FromOther {
		h.Other()
	}
	if h.how == ByShutdown {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		err := x.Shutdown(ctx)
		if err == nil || !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "1 callbacks still running") {
			t.Errorf("Shutdown with a callback held = %v, want a ShutdownError counting 1", err)
		}
	}
	if h.how == ByClose {
		start := time.Now()
		err := x.Close()
		var se *iec60870.ShutdownError
		if !errors.As(err, &se) || se.Running != 1 || !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Close with a callback held = %v, want a ShutdownError counting 1", err)
		}
		if d := time.Since(start); d < iec60870.DefaultDrainTimeout || d > iec60870.DefaultDrainTimeout+time.Second {
			t.Errorf("Close with a callback held returned after %v, want %v", d, iec60870.DefaultDrainTimeout)
		}
		if n, total := x.Abandoned(), x.AbandonedTotal(); n != 1 || total != 1 {
			t.Errorf("Abandoned, AbandonedTotal = %d, %d with the callback held, want 1, 1", n, total)
		}
	}
	if peer != nil {
		peer()
	}
	synctest.Wait()
	Abandoned(t, before, 1)
	close(h.release)
	synctest.Wait()
	Abandoned(t, before, 0)
	if h.how == ByClose {
		if n, total := x.Abandoned(), x.AbandonedTotal(); n != 0 || total != 1 {
			t.Errorf("Abandoned, AbandonedTotal = %d, %d after the release, want 0, 1", n, total)
		}
	}
	if err := x.Close(); err != nil {
		t.Errorf("Close after the release: %v", err)
	}
	if d, ok := x.(interface{ Done() <-chan struct{} }); ok {
		select {
		case <-d.Done():
		default:
			t.Error("Done is not closed")
		}
	}
}

// Ways are the C11 ways to close, for subtests.
var Ways = []string{ByShutdown, ByClose, FromCallback}

// AllWays adds FromOther, for a station that sets Held.Other.
var AllWays = []string{ByShutdown, ByClose, FromCallback, FromOther}
