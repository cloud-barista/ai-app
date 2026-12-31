package mcpclient

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"testing"
	"time"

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
