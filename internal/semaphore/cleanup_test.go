package semaphore

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ish-hcc/ai-agent-proto/internal/config"
)

// serveWrapped serves wrap in front of fake and returns a client for it.
func serveWrapped(t *testing.T, fake *fakeSemaphore, wrap func(w http.ResponseWriter, r *http.Request, next http.Handler)) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { wrap(w, r, fake) }))
	t.Cleanup(srv.Close)
	return NewClient(config.SemaphoreConfig{URL: srv.URL, Username: "admin", Password: "pw", Project: "aiapp",
		PlaybookDir: "/ansible", PollInterval: 5 * time.Millisecond, Timeout: 5 * time.Second})
}

// isRunCreate reports whether r registers the key or the inventory of a run or
// starts its task, rather than what every run shares.
func isRunCreate(fake *fakeSemaphore, r *http.Request, kind string) bool {
	return r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/"+kind) && fake.count("templates") == 1
}

func TestRunLeavesNothingWhenACreateIsNotAnswered(t *testing.T) {
	for _, kind := range []string{"keys", "inventory", "tasks"} {
		for name, answer := range map[string]func(cancel func(), w http.ResponseWriter, rec *httptest.ResponseRecorder){
			"caller cancels": func(cancel func(), w http.ResponseWriter, rec *httptest.ResponseRecorder) {
				cancel()
				time.Sleep(20 * time.Millisecond)
				w.WriteHeader(rec.Code)
				_, _ = w.Write(rec.Body.Bytes())
			},
			"connection breaks": func(func(), http.ResponseWriter, *httptest.ResponseRecorder) {
				panic(http.ErrAbortHandler)
			},
			"proxy answers 502": func(_ func(), w http.ResponseWriter, _ *httptest.ResponseRecorder) {
				w.WriteHeader(http.StatusBadGateway)
			},
		} {
			fake := newFakeSemaphore()
			fake.statuses = []string{StatusRunning}
			ctx, cancel := context.WithCancel(context.Background())
			c := serveWrapped(t, fake, func(w http.ResponseWriter, r *http.Request, next http.Handler) {
				if !isRunCreate(fake, r, kind) {
					next.ServeHTTP(w, r)
					return
				}
				rec := httptest.NewRecorder()
				next.ServeHTTP(rec, r)
				answer(cancel, w, rec)
			})

			result, err := c.Run(ctx, testSpec())
			cancel()
			if err == nil || len(result.CleanupErrors) != 0 {
				t.Errorf("%s, %s: Run = %+v, %v, want an error and a clean end", kind, name, result, err)
			}
			assertCleanedUp(t, fake)
			if want := kind == "tasks"; fake.stopped != want || (result.TaskID != 0) != want {
				t.Errorf("%s, %s: stopped = %v, task %d, want a started task found and stopped", kind, name, fake.stopped, result.TaskID)
			}
			if t.Failed() {
				return
			}
		}
	}
}

func TestRunReportsAKeyItCouldNotLookFor(t *testing.T) {
	fake := newFakeSemaphore()
	broken := false
	c := serveWrapped(t, fake, func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		if broken || isRunCreate(fake, r, "keys") {
			broken = true
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		next.ServeHTTP(w, r)
	})
	result, err := c.Run(context.Background(), testSpec())
	if err == nil || len(result.CleanupErrors) != 1 || !strings.Contains(result.CleanupErrors[0], "may still be stored") {
		t.Errorf("Run = %+v, %v, want the key named as possibly left", result, err)
	}
}

func TestRunCleansUpWithinOneDeadline(t *testing.T) {
	for name, hangs := range map[string]func(r *http.Request) bool{
		"stop and log": func(r *http.Request) bool {
			return strings.HasSuffix(r.URL.Path, "/stop") || strings.HasSuffix(r.URL.Path, "/output")
		},
		"everything": func(*http.Request) bool { return true },
	} {
		fake := newFakeSemaphore()
		fake.statuses = []string{StatusRunning}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		stopHanging := make(chan struct{})
		c := serveWrapped(t, fake, func(w http.ResponseWriter, r *http.Request, next http.Handler) {
			if ctx.Err() != nil && hangs(r) {
				<-stopHanging
				return
			}
			next.ServeHTTP(w, r)
		})
		t.Cleanup(func() { close(stopHanging) })
		c.cleanupTimeout, c.cleanupReserve = time.Second, 500*time.Millisecond
		var cancelled time.Time
		spec := testSpec()
		spec.Progress = func(RunProgress) {
			if cancelled.IsZero() {
				cancelled = time.Now()
				cancel()
			}
		}

		result, err := c.Run(ctx, spec)
		took := time.Since(cancelled)
		if err == nil || took > 2*time.Second {
			t.Errorf("%s: Run ended %s after the cancel with %v, want about %s", name, took, err, c.cleanupTimeout)
		}
		if name == "everything" {
			if len(result.CleanupErrors) != 2 {
				t.Errorf("%s: cleanup errors = %q, want the inventory and the key", name, result.CleanupErrors)
			}
			continue
		}
		if len(result.CleanupErrors) != 0 {
			t.Errorf("%s: cleanup errors = %q", name, result.CleanupErrors)
		}
		assertCleanedUp(t, fake)
	}
}
