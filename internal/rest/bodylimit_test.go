package rest

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ish-hcc/ai-agent-proto/internal/config"
	"github.com/ish-hcc/ai-agent-proto/internal/tools"
)

func TestBodyLimit(t *testing.T) {
	var forwarded int
	engineSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		forwarded = len(body)
	}))
	t.Cleanup(engineSrv.Close)
	proxying := NewAppServer(&config.Config{Engine: config.EngineConfig{URL: engineSrv.URL}},
		AppDependencies{Tools: tools.NewRegistry(true)})
	app, _, _ := newNodeDeployServer(t, true)
	engineServer := newTestEngineServer(t, "")

	const workflow = "/aiapp/engine/workflows/status"
	for _, tc := range []struct {
		name, path string
		s          *Server
		size, want int
	}{
		{"deployment at the bound", "/aiapp/deployments", app, maxRequestBody, http.StatusBadRequest},
		{"deployment over it", "/aiapp/deployments", app, maxRequestBody + 1, http.StatusRequestEntityTooLarge},
		{"MCP over it", "/aiapp/mcp", app, maxRequestBody + 1, http.StatusRequestEntityTooLarge},
		{"forwarded at the bound", workflow, proxying, maxRequestBody, http.StatusOK},
		{"forwarded over it", workflow, proxying, maxRequestBody + 1, http.StatusRequestEntityTooLarge},
		{"workflow at its bound", workflow, engineServer, workflowBodyLimit, http.StatusBadRequest},
		{"workflow over it", workflow, engineServer, workflowBodyLimit + 1, http.StatusRequestEntityTooLarge},
	} {
		for _, chunked := range []bool{false, true} {
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(strings.Repeat("a", tc.size)))
			req.Host = testHost
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			if chunked {
				req.ContentLength = -1
			}
			forwarded = 0
			rec := httptest.NewRecorder()
			tc.s.echo.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Errorf("%s, chunked %t = %d %.200s, want %d", tc.name, chunked, rec.Code, rec.Body.String(), tc.want)
			}
			if tc.s == proxying && tc.want == http.StatusOK && forwarded != tc.size {
				t.Errorf("%s, chunked %t: forwarded %d bytes, want %d", tc.name, chunked, forwarded, tc.size)
			}
		}
	}
}

// startServer runs s as Start does, on a free port.
func startServer(t *testing.T, s *Server) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s.echo.Listener = ln
	done := make(chan error, 1)
	go func() { done <- s.Start() }()
	t.Cleanup(func() {
		_ = s.echo.Close()
		if err := <-done; err != nil {
			t.Errorf("Start: %v", err)
		}
	})
	return ln.Addr().String()
}

func TestServerTimeouts(t *testing.T) {
	for name, s := range map[string]*Server{"app": newTestServers(t, ""), "engine": newTestEngineServer(t, "")} {
		srv := s.echo.Server
		if srv.ReadHeaderTimeout != readHeaderTimeout || srv.IdleTimeout != idleTimeout {
			t.Errorf("%s: header timeout %s, idle timeout %s", name, srv.ReadHeaderTimeout, srv.IdleTimeout)
		}
		// Either would cut an upload, an MCP stream or a workflow that waits
		// for its deployment.
		if srv.ReadTimeout != 0 || srv.WriteTimeout != 0 {
			t.Errorf("%s: read timeout %s, write timeout %s, want none", name, srv.ReadTimeout, srv.WriteTimeout)
		}
	}
}

func TestHeaderTimeoutLeavesASlowBodyAlone(t *testing.T) {
	s := newTestServers(t, "")
	const timeout = 200 * time.Millisecond
	s.echo.Server.ReadHeaderTimeout = timeout
	addr := startServer(t, s)
	dial := func() net.Conn {
		conn, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
		return conn
	}

	half := dial()
	_, _ = fmt.Fprint(half, "GET /aiapp/readyz HTTP/1.1\r\nHost: localhost\r\nX-Slow: ")
	if _, err := io.ReadAll(half); err != nil {
		t.Errorf("a connection that never ends its headers was left open: %v", err)
	}

	const head = "--b\r\nContent-Disposition: form-data; name=\"name\"\r\n\r\nslow\r\n--b\r\nContent-Disposition: form-data; name=\"script\"\r\n\r\n"
	const tail = "echo hi\r\n--b--\r\n"
	slow := dial()
	_, _ = fmt.Fprintf(slow, "POST /aiapp/apps HTTP/1.1\r\nHost: localhost\r\nContent-Type: multipart/form-data; boundary=b\r\nContent-Length: %d\r\n\r\n%s",
		len(head)+len(tail), head)
	time.Sleep(3 * timeout)
	_, _ = fmt.Fprint(slow, tail)
	resp, err := http.ReadResponse(bufio.NewReader(slow), nil)
	if err != nil {
		t.Fatalf("slow upload: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("slow upload = %d, want 200", resp.StatusCode)
	}
}
