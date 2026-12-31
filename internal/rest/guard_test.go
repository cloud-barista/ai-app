package rest

import (
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ish-hcc/ai-agent-proto/internal/config"
	"github.com/ish-hcc/ai-agent-proto/internal/mcpclient"
	"github.com/ish-hcc/ai-agent-proto/internal/tools"
)

func TestHostAllowed(t *testing.T) {
	allowed := []string{"aiapp.example.com"}
	for host, want := range map[string]bool{
		"127.0.0.1:8090": true, "203.0.113.7": true, "[::1]:8090": true, "[::1]": true, "[fe80::1]:8090": true,
		"localhost": true, "LOCALHOST:8090": true, "localhost.:8090": true, "console.localhost:8090": true,
		"ai-app-server:8090": true, "ai_app": true, "host.docker.internal:8090": true, "": true,
		"aiapp.example.com": true, "AIAPP.example.com.:443": true,

		"evil.example": false, "evil.example:8090": false, "sub.aiapp.example.com": false,
		"aiapp.example.com.evil.example": false, "xaiapp.example.com": false, "127.0.0.1.evil.example:8090": false,
		"localhost.evil.example": false, "notlocalhost.example": false, "evil.": false, "ai.:8090": false,
		"host.docker.internal.evil.example": false, "[evil.example]:8090": false, ":8090": false,
	} {
		if got := hostAllowed(host, allowed); got != want {
			t.Errorf("hostAllowed(%q) = %t, want %t", host, got, want)
		}
	}
}

// guardRequest is one request a browser or another client makes.
type guardRequest struct {
	method, path, host, origin, site, auth, contentType, body string
}

func (g guardRequest) send(s *Server) *httptest.ResponseRecorder {
	req := httptest.NewRequest(g.method, g.path, strings.NewReader(g.body))
	req.Host = g.host
	for name, value := range map[string]string{
		"Origin": g.origin, "Sec-Fetch-Site": g.site, "Authorization": g.auth, "Content-Type": g.contentType,
	} {
		if value != "" {
			req.Header.Set(name, value)
		}
	}
	rec := httptest.NewRecorder()
	s.echo.ServeHTTP(rec, req)
	return rec
}

func TestGuardRefusesOtherSites(t *testing.T) {
	const get, post, del = http.MethodGet, http.MethodPost, http.MethodDelete
	const evil = "http://evil.example"
	open := newTestServers(t, "")
	closed := newTestServers(t, testToken)
	bearer := "Bearer " + testToken

	cases := []struct {
		name string
		s    *Server
		req  guardRequest
		want string // a part of the refusal, or "" when the request must pass
	}{
		{"curl", open, guardRequest{method: del, path: "/aiapp/apps/x", host: "localhost:8090"}, ""},
		{"console over https", open, guardRequest{method: del, path: "/aiapp/apps/x", host: "203.0.113.7:8090",
			origin: "https://aiapp.example.com", site: "same-origin"}, ""},
		{"console over http", open, guardRequest{method: del, path: "/aiapp/apps/x", host: "203.0.113.7:8090",
			origin: "http://203.0.113.7:8090"}, ""},
		{"readiness by name", open, guardRequest{method: get, path: "/aiapp/readyz", host: "aiapp.example.com"}, ""},
		{"any host with a token", closed, guardRequest{method: get, path: "/aiapp/apps", host: "aiapp.example.com",
			auth: bearer}, ""},

		{"other site", open, guardRequest{method: del, path: "/aiapp/apps/x", host: "localhost:8090",
			origin: evil, site: "cross-site"}, "another site"},
		{"other port of the host", open, guardRequest{method: del, path: "/aiapp/apps/x", host: "localhost:8090",
			origin: "http://localhost:3000", site: "same-site"}, "another site"},
		{"other site, old browser", open, guardRequest{method: del, path: "/aiapp/apps/x", host: "localhost:8090",
			origin: evil}, "AIAPP_ALLOWED_HOSTS"},
		{"opaque origin", open, guardRequest{method: del, path: "/aiapp/apps/x", host: "localhost:8090",
			origin: "null"}, "AIAPP_ALLOWED_HOSTS"},
		{"other site with a token", closed, guardRequest{method: del, path: "/aiapp/apps/x", host: "localhost:8090",
			origin: evil, auth: bearer}, "AIAPP_ALLOWED_HOSTS"},
		{"other site through the engine proxy", open, guardRequest{method: post, path: "/aiapp/engine/workflows/deploy",
			host: "localhost:8090", origin: evil, body: "{}"}, "AIAPP_ALLOWED_HOSTS"},
		{"re-pointed name", open, guardRequest{method: get, path: "/aiapp/apps", host: "evil.example:8090",
			site: "same-origin"}, "AIAPP_ALLOWED_HOSTS"},
		{"re-pointed name, encoded path", open, guardRequest{method: get, path: "/aiapp/%61pps", host: "evil.example:8090"},
			"AIAPP_ALLOWED_HOSTS"},
		{"re-pointed name to MCP", open, guardRequest{method: post, path: "/aiapp/mcp", host: "evil.example:8090",
			origin: evil + ":8090", contentType: "application/json", body: "{}"}, "AIAPP_AUTH_TOKEN"},
	}
	for _, tc := range cases {
		rec := tc.req.send(tc.s)
		if refused := rec.Code == http.StatusForbidden; refused != (tc.want != "") || !strings.Contains(rec.Body.String(), tc.want) {
			t.Errorf("%s: %d %s, want refusal %q", tc.name, rec.Code, rec.Body.String(), tc.want)
		}
	}
}

func TestGuardAnswersToAllowedHosts(t *testing.T) {
	s := NewAppServer(&config.Config{Server: config.ServerConfig{AllowedHosts: []string{"aiapp.example.com"}}},
		AppDependencies{Tools: tools.NewRegistry(true)})
	for _, req := range []guardRequest{
		{method: http.MethodGet, path: "/aiapp/tools", host: "aiapp.example.com"},
		// A proxy in front of plain HTTP that changes the Host.
		{method: http.MethodPost, path: "/aiapp/mcp", host: "127.0.0.1:8090", origin: "http://aiapp.example.com"},
	} {
		if rec := req.send(s); rec.Code == http.StatusForbidden {
			t.Errorf("%s %s = %d %s", req.method, req.path, rec.Code, rec.Body.String())
		}
	}
	refused := guardRequest{method: http.MethodPost, path: "/aiapp/mcp", host: "127.0.0.1:8090",
		origin: "http://aiapp.example.com", site: "cross-site"}
	if rec := refused.send(s); rec.Code != http.StatusForbidden {
		t.Errorf("a cross-site request from an allowed name = %d, want 403", rec.Code)
	}
}

// The server listens on a loopback address here, as one behind a proxy on the
// same machine does.
func TestAllowedHostReachesMCPOnLoopback(t *testing.T) {
	s := NewAppServer(&config.Config{Server: config.ServerConfig{AllowedHosts: []string{"aiapp.example.com"}}},
		AppDependencies{Tools: tools.NewRegistry(true)})
	srv := httptest.NewServer(s.echo)
	t.Cleanup(srv.Close)

	send := func(host string) (int, string) {
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/aiapp/mcp", strings.NewReader(
			`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Host = host
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body)
	}
	if code, body := send("aiapp.example.com"); code != http.StatusOK {
		t.Errorf("MCP under an allowed name = %d %s", code, body)
	}
	if code, body := send("evil.example"); code != http.StatusForbidden || !strings.Contains(body, "AIAPP_ALLOWED_HOSTS") {
		t.Errorf("MCP under another name = %d %s", code, body)
	}
}

func TestEngineTakesConsoleRequestsForwardedByAIApp(t *testing.T) {
	engineSrv := httptest.NewServer(newTestEngineServer(t, "").echo)
	t.Cleanup(engineSrv.Close)
	s := NewAppServer(&config.Config{Engine: config.EngineConfig{URL: engineSrv.URL}},
		AppDependencies{Tools: tools.NewRegistry(true)})

	req := guardRequest{method: http.MethodPost, path: "/aiapp/engine/workflows/rollout", host: "203.0.113.7:8090",
		origin: "http://203.0.113.7:8090", contentType: "application/json; charset=utf-8", body: "{}"}
	if rec := req.send(s); rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "workflow") {
		t.Errorf("console request = %d %s, want the engine to answer 404 for an unknown workflow", rec.Code, rec.Body.String())
	}

	c := mcpclient.New(serve(t, s)+"/aiapp/engine/mcp", "")
	t.Cleanup(func() { _ = c.Close() })
	if err := c.Prepare(t.Context()); err != nil {
		t.Errorf("engine MCP through AI-App: %v", err)
	}
}

func serve(t *testing.T, s *Server) string {
	t.Helper()
	srv := httptest.NewServer(s.echo)
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestEngineWorkflowTakesJSONOnly(t *testing.T) {
	s := newTestEngineServer(t, "")
	form := multipart.NewWriter(io.Discard).FormDataContentType()
	for _, tc := range []struct {
		contentType, body string
		want              int
	}{
		{"application/json", `{}`, http.StatusBadRequest},
		{"Application/JSON; charset=utf-8", `{}`, http.StatusBadRequest},
		{"", "", http.StatusBadRequest},
		{"text/plain", "", http.StatusBadRequest},
		{"", `{}`, http.StatusUnsupportedMediaType},
		{"text/plain", `{}`, http.StatusUnsupportedMediaType},
		{"text/plain; application/json", `{}`, http.StatusUnsupportedMediaType},
		{"application/x-www-form-urlencoded", `{}`, http.StatusUnsupportedMediaType},
		{form, `{}`, http.StatusUnsupportedMediaType},
	} {
		rec := guardRequest{method: http.MethodPost, path: "/aiapp/engine/workflows/deploy", host: testHost,
			contentType: tc.contentType, body: tc.body}.send(s)
		if rec.Code != tc.want {
			t.Errorf("Content-Type %q, body %q = %d %s, want %d", tc.contentType, tc.body, rec.Code, rec.Body.String(), tc.want)
		}
	}
}
