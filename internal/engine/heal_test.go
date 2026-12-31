package engine

import (
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ish-hcc/ai-agent-proto/internal/model"
)

func TestOnlyOneHealOfATargetAtATime(t *testing.T) {
	failed := func(id string, req DeployInput) model.NodeDeployment {
		return deployment(id, model.NodeDeployFailed, false, req)
	}
	fake := &fakeApp{progress: []string{model.NodeDeployDeploying}, records: map[string]model.NodeDeployment{
		"old-1": failed("old-1", modelRequest("web", "db")),
		"old-2": failed("old-2", modelRequest("db")),
		"old-3": failed("old-3", modelRequest("other")),
	}}
	e := newEngineBehind(t, fake, func(string, *atomic.Value) bool { return false })
	WithDeploymentWait(time.Minute, time.Millisecond)(e)

	first := make(chan *Run, 1)
	go func() { first <- execute(t, e, WorkflowHeal, HealInput{DeploymentID: "old-1"}) }()
	for fake.count("create_deployment") == 0 {
		time.Sleep(time.Millisecond)
	}
	for _, id := range []string{"old-1", "old-2"} {
		run := execute(t, e, WorkflowHeal, HealInput{DeploymentID: id})
		if run.Status != RunFailed || !strings.Contains(run.Message, "being healed") {
			t.Errorf("heal of %s beside the first = %s: %s, want it refused", id, run.Status, run.Message)
		}
	}
	if n := fake.count("create_deployment"); n != 1 {
		t.Errorf("%d deployments created, want 1", n)
	}

	fake.mu.Lock()
	fake.progress = []string{model.NodeDeployRunning}
	fake.mu.Unlock()
	if run := <-first; run.Status != RunSucceeded {
		t.Errorf("first heal = %s: %s", run.Status, run.Message)
	}
	for _, id := range []string{"old-2", "old-3"} {
		if run := execute(t, e, WorkflowHeal, HealInput{DeploymentID: id}); run.Status != RunSucceeded {
			t.Errorf("heal of %s after the first = %s: %s", id, run.Status, run.Message)
		}
	}
}
