package nodedeploy

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ish-hcc/ai-agent-proto/internal/model"
	"github.com/ish-hcc/ai-agent-proto/internal/semaphore"
)

// gateProber holds the first SSH probe until released.
type gateProber struct {
	once             sync.Once
	entered, release chan struct{}
}

func (g *gateProber) Probe(context.Context, string, int, string, string) error {
	first := false
	g.once.Do(func() { first = true })
	if first {
		close(g.entered)
		<-g.release
	}
	return nil
}

// overtaken creates an app deployment on vm1, holds it before it takes the
// node, runs later in between, and returns the first deployment once it ended.
func overtaken(t *testing.T, f *fixture, later func()) *model.NodeDeployment {
	t.Helper()
	gate := &gateProber{entered: make(chan struct{}), release: make(chan struct{})}
	f.svc.opts.SSHProber = gate
	a, err := f.svc.Create(context.Background(), appReq("vm1"))
	if err != nil {
		t.Fatal(err)
	}
	<-gate.entered
	time.Sleep(2 * time.Millisecond)
	later()
	close(gate.release)
	return waitFinished(t, f.svc, a.ID)
}

func TestADeploymentOvertakenOnItsNodeDoesNotReplaceTheNewerOne(t *testing.T) {
	f := newFixture(t, false)
	var b *model.NodeDeployment
	a := overtaken(t, f, func() { b = deployed(t, f, appReq("vm1")) })
	if a.Status != model.NodeDeployFailed || len(a.Nodes[0].Steps) != 0 {
		t.Errorf("overtaken deployment = %s with %d playbooks run, want failed with none", a.Status, len(a.Nodes[0].Steps))
	}
	if got := endpointKeys(endpointsOf(f, EndpointFilter{})); !slices.Equal(got, []string{"vm1 app-web " + b.ID}) {
		t.Errorf("endpoints = %v, want the newer deployment %s", got, b.ID)
	}
	if last := f.runner.runs[len(f.runner.runs)-1]; last.ExtraVars["deployment_id"] != b.ID {
		t.Errorf("the last playbook on the node is of %v, want %s", last.ExtraVars["deployment_id"], b.ID)
	}
}

func TestADeploymentRemovedMeanwhileStillKeepsAnOlderOneOffTheNode(t *testing.T) {
	f := newFixture(t, false)
	a := overtaken(t, f, func() {
		b := deployed(t, f, appReq("vm1"))
		if _, err := f.svc.Remove(context.Background(), b.ID); err != nil {
			t.Fatal(err)
		}
		waitRemoved(t, f.svc, b.ID)
	})
	if a.Status != model.NodeDeployFailed {
		t.Errorf("overtaken deployment = %s, want failed: the endpoint listing would not show it", a.Status)
	}
}

func TestANewerDeploymentThatNeverStartedDoesNotHoldUpAnOlderOne(t *testing.T) {
	f := newFixture(t, false)
	a := overtaken(t, f, func() {
		f.runner.mu.Lock()
		f.runner.statuses["203.0.113.11 "+PlaybookInstallDocker] = semaphore.StatusError
		f.runner.mu.Unlock()
		if b := deployed(t, f, appReq("vm1")); b.Status != model.NodeDeployFailed {
			t.Fatalf("newer deployment = %s, want failed", b.Status)
		}
		f.runner.mu.Lock()
		delete(f.runner.statuses, "203.0.113.11 "+PlaybookInstallDocker)
		f.runner.mu.Unlock()
		dry := runningApp("dry", time.Now().UTC(), "vm1")
		dry.DryRun, dry.Status, dry.Nodes[0].Status = true, model.NodeDeployDryRun, model.NodeDeployDryRun
		storeRecord(t, f, dry)
	})
	if a.Status != model.NodeDeployRunning {
		t.Errorf("older deployment = %s: %s, want running", a.Status, a.Nodes[0].Error)
	}
}
