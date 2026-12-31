package mcpclient

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"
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
