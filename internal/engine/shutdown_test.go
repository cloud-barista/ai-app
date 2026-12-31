package engine

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ish-hcc/ai-agent-proto/internal/model"
)

func TestShutdownArchivesTheRunsInProgress(t *testing.T) {
	fake := &fakeApp{progress: []string{model.NodeDeployDeploying}}
	creating, answer := make(chan struct{}), make(chan struct{})
	var creates atomic.Int32
	e := newEngineBehind(t, fake, func(body string, _ *atomic.Value) bool {
		if strings.Contains(body, `"create_deployment"`) && creates.Add(1) == 2 {
			close(creating)
			<-answer
		}
		return false
	})
	WithDeploymentWait(time.Minute, time.Second)(e)

	runs := make(chan *Run, 2)
	go func() { runs <- execute(t, e, WorkflowDeploy, modelRequest("web")) }()
	for fake.count("get_deployment") == 0 {
		time.Sleep(time.Millisecond)
	}
	go func() { runs <- execute(t, e, WorkflowDeploy, modelRequest("db")) }()
	<-creating

	stopped := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		stopped <- e.Shutdown(ctx)
	}()
	waiting := <-runs
	select {
	case err := <-stopped:
		t.Errorf("Shutdown returned %v before the create was answered", err)
	default:
	}
	close(answer)
	created := <-runs
	if err := <-stopped; err != nil {
		t.Fatalf("Shutdown = %v", err)
	}

	for name, run := range map[string]*Run{"waiting": waiting, "creating": created} {
		kept, err := e.GetRun(run.RunID)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var d model.NodeDeployment
		if json.Unmarshal(kept.Steps[1].Output, &d) != nil || d.ID == "" {
			t.Errorf("%s: the archived run does not name its deployment: %s", name, kept.Steps[1].Output)
		}
		if kept.Status != RunFailed || !strings.Contains(kept.Message, ErrStopping.Error()) {
			t.Errorf("%s: archived %s: %s, want it to say the engine stopped", name, kept.Status, kept.Message)
		}
	}
	if _, err := e.Status(context.Background(), "ns", StatusInput{DeploymentID: "dep-1"}); !errors.Is(err, ErrStopping) {
		t.Errorf("run after Shutdown = %v, want ErrStopping", err)
	}
}

func TestApplyCutShortByShutdownGoesOn(t *testing.T) {
	a := newApprovals(t, "flow-1")
	a.app.progress = []string{model.NodeDeployDeploying}
	body, _ := json.Marshal(a.request("flow-1", 1, 1))
	if _, err := a.registry.Call(context.Background(), "etri", "apply_approved_revision", body); err != nil {
		t.Fatal(err)
	}
	for a.app.count("get_deployment") == 0 {
		time.Sleep(time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := a.live.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}

	a.app.mu.Lock()
	a.app.progress = nil
	a.app.mu.Unlock()
	a.start()
	receipt, err := a.apply(a.request("flow-1", 1, 1))
	if err != nil || receipt.Status != applySucceeded || a.created() != 2 {
		t.Errorf("apply after the restart = %+v, %v with %d deployments, want it finished with 2", receipt, err, a.created())
	}
}
