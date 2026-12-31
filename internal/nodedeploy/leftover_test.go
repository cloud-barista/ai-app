package nodedeploy

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ish-hcc/ai-agent-proto/internal/model"
	"github.com/ish-hcc/ai-agent-proto/internal/semaphore"
)

// leftoverRunner is a fakeRunner that also cleans up leftover runs. The first
// answer is an error, as from a Semaphore that is not up yet.
type leftoverRunner struct {
	*fakeRunner
	mu      sync.Mutex
	asked   []string
	release chan struct{}
}

func (r *leftoverRunner) CleanLeftover(ctx context.Context, runName string, taskID int) (string, error) {
	r.mu.Lock()
	r.asked = append(r.asked, fmt.Sprintf("%s %d", runName, taskID))
	first := len(r.asked) == 1
	r.mu.Unlock()
	if first {
		return "", errors.New("connection refused")
	}
	select {
	case <-r.release:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	return semaphore.StatusStopped, nil
}

// restartWith starts a second service on the record file of f with runner r.
func restartWith(t *testing.T, f *fixture, r Runner) *Service {
	t.Helper()
	interval := leftoverInterval
	leftoverInterval = time.Millisecond
	store, err := OpenStore(f.store)
	if err != nil {
		t.Fatal(err)
	}
	svc := NewService(f.svc.tb, r, f.svc.models, f.svc.apps, store, nil, f.svc.opts)
	t.Cleanup(func() {
		_ = svc.Shutdown(context.Background())
		leftoverInterval = interval
	})
	return svc
}

func TestARedeployWaitsUntilTheTaskOfAKilledProcessEnded(t *testing.T) {
	f := newFixture(t, false)
	ctx := context.Background()
	killed := runningApp("0b5d3c1e-1111-4a00-8000-000000000001", time.Now().UTC().Add(-time.Minute), "vm1")
	killed.Status, killed.Nodes[0].Status = model.NodeDeployDeploying, model.NodeDeployDeploying
	ended := time.Now().UTC()
	killed.Nodes[0].Node = &model.NodeDeployNode{CSP: "aws"}
	killed.Nodes[0].Steps[0].TaskID, killed.Nodes[0].Steps[0].FinishedAt = 6, &ended
	killed.Nodes[0].Steps[1].TaskID, killed.Nodes[0].Steps[1].Status = 7, semaphore.StatusRunning
	storeRecord(t, f, killed)

	runner := &leftoverRunner{fakeRunner: f.runner, release: make(chan struct{})}
	svc := restartWith(t, f, runner)
	again, err := svc.Create(ctx, appReq("vm1"))
	if err != nil {
		t.Fatal(err)
	}
	p, _ := svc.Progress(ctx, again.ID)
	for deadline := time.Now().Add(5 * time.Second); p.Nodes[0].Phase != PhaseWaitingNodeLock && time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		p, _ = svc.Progress(ctx, again.ID)
	}
	time.Sleep(20 * time.Millisecond)
	if f.runner.count() != 0 || p.Nodes[0].Phase != PhaseWaitingNodeLock {
		t.Errorf("%d playbooks ran in phase %s while the old task runs, want none, waiting for the node", f.runner.count(), p.Nodes[0].Phase)
	}
	close(runner.release)
	if d := waitFinished(t, svc, again.ID); d.Status != model.NodeDeployRunning {
		t.Errorf("redeploy = %s: %s", d.Status, d.Nodes[0].Error)
	}
	if !slices.Equal(runner.asked, []string{"0b5d3c1e-aws-vm1 7", "0b5d3c1e-aws-vm1 7"}) {
		t.Errorf("asked to clean up %q, want only the unfinished step, twice", runner.asked)
	}
	d, _ := svc.Get(ctx, killed.ID)
	st := d.Nodes[0].Steps[1]
	if st.Status != semaphore.StatusStopped || st.FinishedAt == nil || len(d.Nodes[0].Notes) != 1 ||
		!strings.Contains(d.Nodes[0].Notes[0], PlaybookCopyAndRun) {
		t.Errorf("step = %+v, notes %q, want stopped with a note", st, d.Nodes[0].Notes)
	}

	next := &leftoverRunner{fakeRunner: f.runner, release: runner.release}
	restartWith(t, f, next)
	time.Sleep(20 * time.Millisecond)
	next.mu.Lock()
	defer next.mu.Unlock()
	if len(next.asked) != 0 {
		t.Errorf("the next start asked again for %q", next.asked)
	}
}

func TestTheNextStartRetriesACleanupThatFailed(t *testing.T) {
	f := newFixture(t, false)
	ended := time.Now().UTC().Add(-time.Minute)
	d := runningApp("0b5d3c1e-1111-4a00-8000-000000000001", ended, "vm1")
	d.Nodes[0].Node = &model.NodeDeployNode{CSP: "aws"}
	for i, name := range []string{PlaybookInstallDocker, PlaybookCopyAndRun, PlaybookComposeDown} {
		if i == len(d.Nodes[0].Steps) {
			d.Nodes[0].Steps = append(d.Nodes[0].Steps, model.NodeDeployStep{Playbook: name, Status: semaphore.StatusRunning})
		}
		d.Nodes[0].Steps[i].TaskID, d.Nodes[0].Steps[i].FinishedAt = i+1, &ended
	}
	d.Nodes[0].Steps[1].CleanupErrors = []string{"failed to delete semaphore key 4"}
	d.Nodes[0].Steps[2].CleanupErrors = []string{"failed to delete semaphore key 5"}
	storeRecord(t, f, d)

	runner := &leftoverRunner{fakeRunner: f.runner, release: make(chan struct{})}
	close(runner.release)
	svc := restartWith(t, f, runner)
	steps := func() []model.NodeDeployStep {
		got, err := svc.Get(context.Background(), d.ID)
		if err != nil {
			t.Fatal(err)
		}
		return got.Nodes[0].Steps
	}
	for deadline := time.Now().Add(5 * time.Second); len(steps()[2].CleanupErrors) > 0 && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	got := steps()
	for i, want := range []string{semaphore.StatusSuccess, semaphore.StatusSuccess, semaphore.StatusStopped} {
		if got[i].Status != want || len(got[i].CleanupErrors) != 0 || !got[i].FinishedAt.Equal(ended) {
			t.Errorf("step %d = %+v, want %s, cleaned up, with its own end", i, got[i], want)
		}
	}
	runner.mu.Lock()
	defer runner.mu.Unlock()
	if !slices.Equal(runner.asked, []string{"0b5d3c1e-aws-vm1 2", "0b5d3c1e-aws-vm1 2", "0b5d3c1e-down-aws-vm1 3"}) {
		t.Errorf("asked to clean up %q, want the two steps with cleanup errors", runner.asked)
	}
}
