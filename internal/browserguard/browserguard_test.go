package browserguard

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ish-hcc/ai-agent-proto/internal/model"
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

func TestHandler(t *testing.T) {
	served := 0
	next := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { served++ })
	send := func(opts Options, host, origin, path string) (int, string) {
		opts.TokenEnv, opts.AnyHostPaths = "THE_TOKEN", []string{"/readyz"}
		req := httptest.NewRequest(http.MethodPost, path, nil)
		req.Host = host
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		rec := httptest.NewRecorder()
		New(opts).Handler(next).ServeHTTP(rec, req)
		var msg model.SimpleMsg
		_ = json.Unmarshal(rec.Body.Bytes(), &msg)
		return rec.Code, msg.Message
	}
	const evil = "http://evil.example"
	for _, tc := range []struct {
		name               string
		opts               Options
		host, origin, path string
		want               string // a part of the refusal, or "" when next serves it
	}{
		{"no browser", Options{}, "recommender:8092", "", "/x", ""},
		{"foreign host", Options{}, "evil.example", "", "/x", "THE_TOKEN"},
		{"foreign host with a token", Options{Token: "t"}, "evil.example", "", "/x", ""},
		{"foreign host on readiness", Options{}, "evil.example", "", "/readyz", ""},
		{"foreign host on readiness, encoded", Options{}, "evil.example", "", "/%2freadyz", "AIAPP_ALLOWED_HOSTS"},
		{"listed host", Options{AllowedHosts: []string{"rec.example.com"}}, "rec.example.com", "", "/x", ""},
		{"foreign origin", Options{}, "localhost", evil, "/x", "AIAPP_ALLOWED_HOSTS"},
		{"foreign origin with a token", Options{Token: "t"}, "localhost", evil, "/x", "AIAPP_ALLOWED_HOSTS"},
		{"foreign origin on readiness", Options{}, "localhost", evil, "/readyz", "AIAPP_ALLOWED_HOSTS"},
		{"listed origin", Options{AllowedHosts: []string{"evil.example"}}, "localhost", evil, "/x", ""},
	} {
		served = 0
		code, message := send(tc.opts, tc.host, tc.origin, tc.path)
		if refused := code == http.StatusForbidden; refused != (tc.want != "") || !strings.Contains(message, tc.want) || served == 1 == refused {
			t.Errorf("%s: %d %q, served %d, want refusal %q", tc.name, code, message, served, tc.want)
		}
	}
}
