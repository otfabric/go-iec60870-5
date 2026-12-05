// SPDX-License-Identifier: MIT

package logx

import (
	"bytes"
	"context"
	"log"
	"log/slog"
	"strings"
	"testing"

	iec60870 "github.com/otfabric/go-iec60870-5"
)

func TestNilLoggerDiscards(t *testing.T) {
	var l *Logger
	if New(nil, "client") != nil || l.With("a", 1) != nil || l.DebugEnabled() {
		t.Fatal("a nil base must give a nil, disabled logger")
	}
	l.Debug("x")
	l.Info("x")
	l.Warn("x")
	l.Error("x")
	l.DebugContext(context.Background(), "x")
	l.WarnContext(context.Background(), "x")
}

func TestFormattedPath(t *testing.T) {
	var buf bytes.Buffer
	l := New(iec60870.NewStdLogger(log.New(&buf, "", 0)), "iec104.server").With("session", 3)
	if !l.DebugEnabled() {
		t.Error("a logger that cannot tell is assumed to take debug entries")
	}
	l.Debug("frame sent", "format", "S", "nr", 7)
	l.Info("listening", "address", ":2404")
	l.Warn("rejected")
	l.Error("handler panic", "panic", "boom")
	l.DebugContext(context.Background(), "request", "type", "C_IC_NA_1")
	l.WarnContext(context.Background(), "retrying", "attempt", 1)
	<-l.Flush()
	want := "DEBUG iec104 server session=3: frame sent format=S nr=7\n" +
		"INFO  iec104 server session=3: listening address=:2404\n" +
		"WARN  iec104 server session=3: rejected\n" +
		"ERROR iec104 server session=3: handler panic panic=boom\n" +
		"DEBUG iec104 server session=3: request type=C_IC_NA_1\n" +
		"WARN  iec104 server session=3: retrying attempt=1\n"
	if buf.String() != want {
		t.Errorf("got:\n%swant:\n%s", buf.String(), want)
	}
}

func TestStructuredPath(t *testing.T) {
	var buf bytes.Buffer
	base := iec60870.NewSlogLogger(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	l := New(base, "iec104.client", "remote", "10.0.0.5:2404").With("path", "a")
	if l.DebugEnabled() {
		t.Error("DebugEnabled at info level")
	}
	l.Debug("dropped")
	l.Info("connection state", "state", "started")
	l.Warn("w")
	l.Error("e")
	l.WarnContext(context.Background(), "retrying", "attempt", 2)
	l.DebugContext(context.Background(), "dropped too")
	<-l.Flush()
	out := buf.String()
	for _, want := range []string{
		`level=INFO msg="connection state" component=iec104.client remote=10.0.0.5:2404 path=a state=started`,
		`level=WARN msg=w component=iec104.client`, `level=ERROR msg=e component=iec104.client`,
		`level=WARN msg=retrying component=iec104.client remote=10.0.0.5:2404 path=a attempt=2`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("misses %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "dropped") {
		t.Errorf("debug entries written at info level:\n%s", out)
	}
}

// A logged byte slice is copied when the entry is queued: the caller may
// reuse it at once, and the entry written on the lane shows what it held
// at the call.
func TestByteSlicesCopiedAtTheCall(t *testing.T) {
	var buf bytes.Buffer
	l := New(iec60870.NewStdLogger(log.New(&buf, "", 0)), "link")
	b := []byte{0x68, 0x04}
	l.Info("frame", "raw", b, "n", 2)
	b[0], b[1] = 0, 0
	<-l.Flush()
	var want bytes.Buffer
	w := New(iec60870.NewStdLogger(log.New(&want, "", 0)), "link")
	w.Info("frame", "raw", []byte{0x68, 0x04}, "n", 2)
	<-w.Flush()
	if buf.String() != want.String() {
		t.Errorf("got %q, want %q", buf.String(), want.String())
	}
}
