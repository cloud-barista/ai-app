package compose

import (
	"encoding/json"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/ish-hcc/ai-agent-proto/internal/model"
)

// askMiddleware reads a list of ASGI scopes on stdin, sends each through
// RequireAPIKey and prints what it was answered: "app" for one that reached
// the server, the HTTP status, or the websocket close code.
const askMiddleware = `
import asyncio, json, sys
from types import SimpleNamespace
from aiapp_require_key import RequireAPIKey

async def ask(scope):
    answers = []
    async def app(scope, receive, send):
        answers.append("app")
    async def send(event):
        if "status" in event or "code" in event:
            answers.append(str(event.get("status", event.get("code"))))
    scope["headers"] = [(k.encode(), v.encode()) for k, v in scope.get("headers") or []]
    if "api_key" in scope:
        scope["app"] = SimpleNamespace(state=SimpleNamespace(args=SimpleNamespace(api_key=scope["api_key"])))
    await RequireAPIKey(app)(scope, None, send)
    return " ".join(answers)

print(json.dumps([asyncio.run(ask(s)) for s in json.load(sys.stdin)]))
`

func TestAPIKeyMiddlewareAsksForTheKeyOnEveryPathButTheOpenOnes(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not installed")
	}
	const key = "k3y-Of.Test~0123456789"
	header := func(pairs ...string) [][2]string {
		out := [][2]string{}
		for i := 0; i < len(pairs); i += 2 {
			out = append(out, [2]string{pairs[i], pairs[i+1]})
		}
		return out
	}
	bearer := header("authorization", "Bearer "+key)
	type scope map[string]any
	post := func(path string, headers [][2]string) scope {
		return scope{"type": "http", "method": "POST", "path": path, "headers": headers}
	}
	cases := []struct {
		scope scope
		want  string
	}{
		{post("/invocations", nil), "401"},
		{post("/pooling", nil), "401"},
		{post("/v1/chat/completions", nil), "401"},
		{post("/health/../invocations", nil), "401"},
		{post("/health/", nil), "401"},
		{post("//health", nil), "401"},
		{post("/invocations", bearer), "app"},
		{post("/invocations", header("authorization", "bearer "+key)), "app"},
		{post("/invocations", header("authorization", "Bearer wrong")), "401"},
		{post("/invocations", header("authorization", "Basic "+key)), "401"},
		{post("/invocations", header("authorization", key)), "401"},
		{post("/health", nil), "app"},
		{post("/metrics", nil), "app"},
		{scope{"type": "http", "method": "GET", "path": "/llm/health", "root_path": "/llm"}, "app"},
		{scope{"type": "http", "method": "GET", "path": "/llm/pooling", "root_path": "/llm"}, "401"},
		{scope{"type": "http", "method": "OPTIONS", "path": "/pooling"}, "401"},
		{scope{"type": "http", "method": "OPTIONS", "path": "/pooling",
			"headers": header("origin", "http://a", "access-control-request-method", "POST")}, "app"},
		{scope{"type": "websocket", "path": "/v1/realtime"}, "1008"},
		{scope{"type": "websocket", "path": "/health"}, "1008"},
		{scope{"type": "websocket", "path": "/v1/realtime", "headers": bearer}, "app"},
		{scope{"type": "lifespan"}, "app"},
		// --api-key among the arguments replaces the key of the environment.
		{scope{"type": "http", "method": "POST", "path": "/pooling", "headers": bearer, "api_key": []string{"other"}}, "401"},
		{scope{"type": "http", "method": "POST", "path": "/pooling",
			"headers": header("authorization", "Bearer other"), "api_key": []string{"other"}}, "app"},
	}
	scopes := make([]scope, len(cases))
	for i, c := range cases {
		scopes[i] = c.scope
	}
	in, err := json.Marshal(scopes)
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	if err := os.WriteFile(dir+"/"+APIKeyFile, APIKeyMiddleware, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(python, "-c", askMiddleware)
	cmd.Env = append(os.Environ(), "PYTHONPATH="+dir, "PYTHONDONTWRITEBYTECODE=1", APIKeyEnv+"="+key)
	cmd.Stdin = strings.NewReader(string(in))
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("python3: %v\n%s", err, stderr.String())
	}
	var got []string
	if err := json.Unmarshal(out, &got); err != nil || len(got) != len(cases) {
		t.Fatalf("answers = %s: %v", out, err)
	}
	for i, c := range cases {
		if got[i] != c.want {
			t.Errorf("%v = %s, want %s", c.scope, got[i], c.want)
		}
	}
}

func TestRenderWithAnAPIKeyLoadsTheMiddlewareLast(t *testing.T) {
	m, a := artifactOf(t, "qwen3-embedding-0.6b", "hf-bf16")
	rendered, err := Render(m, a, engineOf(t, model.RuntimeVLLM), Options{
		APIKey: "k3y-Of.Test~0123456789",
		Args:   []string{"--middleware", "mine.Middleware"},
		Env:    map[string]string{"PYTHONPATH": "/mine"},
	})
	if err != nil {
		t.Fatal(err)
	}
	dockerComposeConfig(t, rendered)
	command := composeCommand(t, rendered)
	if want := []string{"--middleware", "mine.Middleware", "--middleware", "aiapp_require_key.RequireAPIKey"}; !slices.Equal(command[len(command)-4:], want) {
		t.Errorf("command = %q, want it to end with %q", command, want)
	}
	for _, want := range []string{`"PYTHONPATH": "/opt/aiapp/python:/mine"`, "- ./aiapp_require_key.py:/opt/aiapp/python/aiapp_require_key.py:ro"} {
		if strings.Count(rendered, want) != 1 {
			t.Errorf("rendered file lacks %q\n%s", want, rendered)
		}
	}

	without, err := Render(m, a, engineOf(t, model.RuntimeVLLM), Options{Env: map[string]string{"PYTHONPATH": "/mine"}})
	if err != nil || strings.Contains(without, "aiapp") || !strings.Contains(without, `"PYTHONPATH": "/mine"`) {
		t.Errorf("without a key: %v\n%s", err, without)
	}
}
