package engine

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ish-hcc/ai-agent-proto/internal/archive"
	"github.com/ish-hcc/ai-agent-proto/internal/mcpclient"
	"github.com/ish-hcc/ai-agent-proto/internal/mcpserver"
	"github.com/ish-hcc/ai-agent-proto/internal/model"
)

// newEngineBehind is newEngine with onCall run before every tools/call, with
// the request body. It answers whether the connection breaks once the tool
// ran. The handler to serve from then on may be swapped.
func newEngineBehind(t *testing.T, fake *fakeApp, onCall func(body string, handler *atomic.Value) bool) *Engine {
	t.Helper()
	var handler atomic.Value
	handler.Store(mcpserver.NewHandler(fake.registry()))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(strings.NewReader(string(body)))
		if strings.Contains(string(body), `"tools/call"`) && onCall(string(body), &handler) {
			handler.Load().(http.Handler).ServeHTTP(httptest.NewRecorder(), r)
			panic(http.ErrAbortHandler)
		}
		handler.Load().(http.Handler).ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	client := mcpclient.New(srv.URL, "")
	t.Cleanup(func() { _ = client.Close() })
	runs, err := archive.NewLog[Run](t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return New(client, runs, WithDeploymentWait(time.Second, time.Millisecond))
}

func TestDeployFollowsTheDeploymentThroughALostConnection(t *testing.T) {
	fake := &fakeApp{progress: []string{model.NodeDeployDeploying, model.NodeDeployDeploying, model.NodeDeployRunning}}
	var reads atomic.Int32
	e := newEngineBehind(t, fake, func(body string, _ *atomic.Value) bool {
		return strings.Contains(body, `"get_deployment"`) && reads.Add(1) <= 3
	})
	run := execute(t, e, WorkflowDeploy, modelRequest("web"))
	if run.Status != RunSucceeded || fake.count("create_deployment") != 1 {
		t.Errorf("run %s (%s) with %d deployments, want success with 1", run.Status, run.Message, fake.count("create_deployment"))
	}
}

func TestDeployIsNotCreatedAgainWhenItsAnswerIsLost(t *testing.T) {
	fake := &fakeApp{}
	e := newEngineBehind(t, fake, func(body string, _ *atomic.Value) bool {
		return strings.Contains(body, `"create_deployment"`)
	})
	run := execute(t, e, WorkflowDeploy, modelRequest("web"))
	if run.Status != RunFailed || fake.count("create_deployment") != 1 {
		t.Errorf("run %s with %d deployments, want failed with 1", run.Status, fake.count("create_deployment"))
	}
}

func TestDeployStopsWhenTheDryRunStateChanged(t *testing.T) {
	fake, live := &fakeApp{dryRun: true}, &fakeApp{}
	var restarted atomic.Bool
	e := newEngineBehind(t, fake, func(body string, handler *atomic.Value) bool {
		if strings.Contains(body, `"get_model"`) && !restarted.Swap(true) {
			handler.Store(mcpserver.NewHandler(live.registry()))
		}
		return false
	})
	run := execute(t, e, WorkflowDeploy, modelRequest("web"))
	if run.Status != RunFailed || !strings.Contains(run.Message, "dry-run state changed from true to false") {
		t.Errorf("run %s: %s, want it stopped by the changed dry-run state", run.Status, run.Message)
	}
	if n := live.count("create_deployment"); n != 0 {
		t.Errorf("%d live deployments created by a dry run", n)
	}
	if _, err := e.Deploy(context.Background(), "ns", modelRequest("web")); err != nil {
		t.Errorf("next run = %v", err)
	}
}

func TestToolListDoesNotWaitForAIAppOncePerTool(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	runs, err := archive.NewLog[Run](t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	registry := NewRegistry(New(mcpclient.New("http://"+l.Addr().String(), ""), runs))
	at := time.Now()
	mcpserver.NewHandler(registry)
	if took := time.Since(at); took > dryRunTimeout+2*time.Second {
		t.Errorf("the MCP server took %s to build beside an AI-App that does not answer", took)
	}
	if !registry.DryRun() {
		t.Error("DryRun = false for an AI-App that does not answer, want true")
	}
}
