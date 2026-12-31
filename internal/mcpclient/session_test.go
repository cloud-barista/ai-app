package mcpclient

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ish-hcc/ai-agent-proto/internal/mcpserver"
	"github.com/ish-hcc/ai-agent-proto/internal/tools"
)

// silentServer accepts connections and never answers.
func silentServer(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			if _, err := l.Accept(); err != nil {
				return
			}
		}
	}()
	return "http://" + l.Addr().String()
}

func TestWaitForAConnectionEndsWithTheCaller(t *testing.T) {
	c := New(silentServer(t), "")
	first := make(chan error, 1)
	started := time.Now()
	go func() { first <- c.Prepare(context.Background()) }()
	for len(c.connecting) == 0 {
		time.Sleep(time.Millisecond)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	at := time.Now()
	if err := c.Prepare(ctx); !errors.Is(err, ErrUnavailable) || time.Since(at) > 2*time.Second {
		t.Errorf("Prepare returned %v after %s, want ErrUnavailable once its context ended", err, time.Since(at))
	}
	at = time.Now()
	if _, _, connected := c.Cached(); connected || time.Since(at) > time.Second {
		t.Errorf("Cached = %v after %s, want no session at once", connected, time.Since(at))
	}
	if err := <-first; !errors.Is(err, ErrUnavailable) || time.Since(started) > connectTimeout+2*time.Second {
		t.Errorf("Prepare without a deadline returned %v after %s, want ErrUnavailable after %s", err, time.Since(started), connectTimeout)
	}
}

func TestACallerThatGivesUpLeavesTheSessionToOthers(t *testing.T) {
	registry := tools.NewRegistry(true)
	started, release := make(chan struct{}, 2), make(chan struct{})
	for name, handle := range map[string]func(){
		"slow": func() { started <- struct{}{}; <-release },
		"fast": func() {},
	} {
		registry.Add(tools.Tool{Name: name, Description: name, Grade: tools.GradeWrite,
			InputSchema: map[string]any{"type": "object"},
			Handle: func(context.Context, string, json.RawMessage) (any, error) {
				handle()
				return map[string]string{"tool": name}, nil
			}})
	}
	c := serve(t, registry)
	if err := c.Prepare(context.Background()); err != nil {
		t.Fatal(err)
	}
	session := c.current()

	other := make(chan error, 1)
	go func() {
		_, err := c.Call(context.Background(), "b", "slow", nil)
		other <- err
	}()
	<-started
	ctx, cancel := context.WithCancel(context.Background())
	quit := make(chan error, 1)
	go func() {
		_, err := c.Call(ctx, "a", "slow", nil)
		quit <- err
	}()
	<-started
	cancel()
	if err := <-quit; !errors.Is(err, ErrUnavailable) {
		t.Errorf("cancelled call = %v, want ErrUnavailable", err)
	}
	if err := c.Prepare(ctx); !errors.Is(err, ErrUnavailable) {
		t.Errorf("Prepare of a caller that is gone = %v, want ErrUnavailable", err)
	}
	if c.current() != session {
		t.Error("the shared session was dropped")
	}
	if _, err := c.Call(context.Background(), "b", "fast", nil); err != nil {
		t.Errorf("next call of another caller = %v", err)
	}
	close(release)
	if err := <-other; err != nil {
		t.Errorf("call in progress of another caller = %v", err)
	}
}

// flaky publishes a read and a write tool that count their calls. The
// connection of the next tools/call breaks, after the tool ran, when breaks is
// set.
type flaky struct {
	reads, writes atomic.Int32
	breaks        atomic.Bool
	handler       atomic.Value
}

func (f *flaky) restart(dryRun bool) {
	registry := tools.NewRegistry(dryRun)
	for name, tool := range map[string]struct {
		grade tools.Grade
		calls *atomic.Int32
	}{"look": {tools.GradeRead, &f.reads}, "change": {tools.GradeWrite, &f.writes}} {
		registry.Add(tools.Tool{Name: name, Description: name, Grade: tool.grade,
			InputSchema: map[string]any{"type": "object"},
			Handle: func(context.Context, string, json.RawMessage) (any, error) {
				tool.calls.Add(1)
				return map[string]string{"tool": name}, nil
			}})
	}
	f.handler.Store(mcpserver.NewHandler(registry))
}

func newFlaky(t *testing.T) (*flaky, *Client) {
	t.Helper()
	f := &flaky{}
	f.restart(false)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(strings.NewReader(string(body)))
		handler := f.handler.Load().(http.Handler)
		if strings.Contains(string(body), "tools/call") && f.breaks.Swap(false) {
			handler.ServeHTTP(httptest.NewRecorder(), r)
			panic(http.ErrAbortHandler)
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	c := New(srv.URL, "")
	t.Cleanup(func() { _ = c.Close() })
	if err := c.Prepare(context.Background()); err != nil {
		t.Fatal(err)
	}
	return f, c
}

func TestReadIsCalledAgainOverANewSession(t *testing.T) {
	f, c := newFlaky(t)
	f.breaks.Store(true)
	if _, err := c.Call(context.Background(), "a", "look", nil); err != nil || f.reads.Load() != 2 {
		t.Errorf("read over a broken connection = %v after %d calls, want it answered by the second", err, f.reads.Load())
	}
	f.restart(true)
	if _, err := c.Call(context.Background(), "a", "look", nil); err != nil {
		t.Errorf("read after the server restarted = %v", err)
	}
	if !c.DryRun() {
		t.Error("DryRun = false, want what the restarted server announced")
	}
}

func TestWriteIsNeverCalledAgain(t *testing.T) {
	f, c := newFlaky(t)
	f.breaks.Store(true)
	if _, err := c.Call(context.Background(), "a", "change", nil); !errors.Is(err, ErrUnavailable) {
		t.Errorf("write over a broken connection = %v, want ErrUnavailable", err)
	}
	if _, err := c.Call(context.Background(), "a", "change", nil); !errors.Is(err, ErrUnavailable) {
		t.Errorf("write without a session = %v, want ErrUnavailable", err)
	}
	if got := f.writes.Load(); got != 1 {
		t.Errorf("the write ran %d times, want 1", got)
	}
}
