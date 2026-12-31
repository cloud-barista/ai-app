package nodedeploy

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ish-hcc/ai-agent-proto/internal/appstore"
	"github.com/ish-hcc/ai-agent-proto/internal/model"
	"github.com/ish-hcc/ai-agent-proto/internal/semaphore"
)

// stageFolders lists the folders two levels below the stage root, as
// "<deployment id>/<folder>".
func stageFolders(t *testing.T, f *fixture) []string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(f.stage, "*", "*"))
	if err != nil {
		t.Fatal(err)
	}
	out := []string{}
	for _, p := range paths {
		rel, _ := filepath.Rel(f.stage, p)
		out = append(out, rel)
	}
	slices.Sort(out)
	return out
}

// wantStage waits until the stage holds just folders: it is cleaned right
// after a deployment is seen to have ended.
func wantStage(t *testing.T, f *fixture, folders ...string) {
	t.Helper()
	slices.Sort(folders)
	deadline := time.Now().Add(5 * time.Second)
	for !slices.Equal(stageFolders(t, f), folders) {
		if time.Now().After(deadline) {
			t.Fatalf("stage = %v, want %v", stageFolders(t, f), folders)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestStageKeepsOnlyTheLatestDeploymentOfAWorkKeyOnANode(t *testing.T) {
	f := newFixture(t, false)
	ctx := context.Background()
	inf := deployed(t, f, modelReq("vm1"))
	old := deployed(t, f, appReq("vm1", "vm2"))
	time.Sleep(2 * time.Millisecond)
	app := deployed(t, f, appReq("vm1"))
	if app.Status != model.NodeDeployRunning {
		t.Fatalf("redeploy = %s: %s", app.Status, app.Nodes[0].Error)
	}
	wantStage(t, f, inf.ID+"/aws-vm1", old.ID+"/azure-vm2", app.ID+"/aws-vm1")
	old, _ = f.svc.Get(ctx, old.ID)
	for deadline := time.Now().Add(5 * time.Second); old.Nodes[0].StageDir != "" && time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		old, _ = f.svc.Get(ctx, old.ID)
	}
	if d := old; d.Nodes[0].StageDir != "" || d.Nodes[1].StageDir == "" {
		t.Errorf("stage dirs of the older record = %q, %q, want only that of vm2", d.Nodes[0].StageDir, d.Nodes[1].StageDir)
	}

	// Taking a deployment down leaves none of its values on the stage.
	if _, err := f.svc.Remove(ctx, app.ID); err != nil {
		t.Fatal(err)
	}
	waitRemoved(t, f.svc, app.ID)
	wantStage(t, f, inf.ID+"/aws-vm1", old.ID+"/azure-vm2")
	// A failed removal keeps it, and so does one still wanted elsewhere.
	f.runner.mu.Lock()
	f.runner.statuses["203.0.113.11 "+PlaybookComposeDown] = semaphore.StatusError
	f.runner.mu.Unlock()
	if _, err := f.svc.Remove(ctx, inf.ID); err != nil {
		t.Fatal(err)
	}
	waitRemoved(t, f.svc, inf.ID)
	wantStage(t, f, inf.ID+"/aws-vm1", old.ID+"/azure-vm2")
}

func TestDryRunsKeepTheirOwnLatestStage(t *testing.T) {
	f := newFixture(t, true)
	ctx := context.Background()
	live := runningApp("0b5d3c1e-1111-4a00-8000-000000000001", time.Now().UTC().Add(-time.Hour), "vm1")
	live.Nodes[0].Node = &model.NodeDeployNode{CSP: "aws"}
	live.Nodes[0].StageDir = filepath.Join(f.stage, live.ID, "aws-vm1")
	storeRecord(t, f, live)
	if err := os.MkdirAll(live.Nodes[0].StageDir, 0o750); err != nil {
		t.Fatal(err)
	}
	var last *model.NodeDeployment
	for range 3 {
		d, err := f.svc.Create(ctx, appReq("vm1"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(d.Nodes[0].StageDir, ScriptFile)); err != nil {
			t.Errorf("a dry run returns without its files: %v", err)
		}
		last = d
		time.Sleep(2 * time.Millisecond)
	}
	wantStage(t, f, live.ID+"/aws-vm1", last.ID+"/aws-vm1")
}

func TestStartingCleansTheStageAndClosesItToOthers(t *testing.T) {
	f := newFixture(t, false)
	mkdir := func(id string) string {
		t.Helper()
		dir := filepath.Join(f.stage, id, "aws-vm1")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	if err := os.MkdirAll(f.stage, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(f.stage, 0o775|os.ModeSetgid); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	ids := []string{"0b5d3c1e-1111-4a00-8000-000000000001", "0b5d3c1e-1111-4a00-8000-000000000002", "0b5d3c1e-1111-4a00-8000-000000000003"}
	for i, id := range ids {
		d := runningApp(id, now.Add(time.Duration(i)*time.Second), "vm1")
		d.Nodes[0].Node = &model.NodeDeployNode{CSP: "aws"}
		d.Nodes[0].StageDir = mkdir(id)
		storeRecord(t, f, d)
	}
	// Folders no record of this service names belong to someone else.
	other := mkdir("0b5d3c1e-9999-4a00-8000-000000000009")
	escape := runningApp("0b5d3c1e-1111-4a00-8000-000000000000", now.Add(-time.Hour), "vm1")
	escape.Nodes[0].Node = &model.NodeDeployNode{CSP: "aws"}
	escape.Nodes[0].StageDir = other
	storeRecord(t, f, escape)

	svc := NewService(f.svc.tb, f.runner, f.svc.models, f.svc.apps, f.svc.store, nil, f.svc.opts)
	t.Cleanup(func() { _ = svc.Shutdown(context.Background()) })
	wantStage(t, f, ids[2]+"/aws-vm1", "0b5d3c1e-9999-4a00-8000-000000000009/aws-vm1")
	if info, _ := os.Stat(f.stage); info.Mode().Perm() != 0o770 || info.Mode()&os.ModeSetgid == 0 {
		t.Errorf("stage root mode = %v, want 0770 with set-GID kept", info.Mode())
	}
}

func TestEveryNodeGetsTheApplicationAccepted(t *testing.T) {
	f := newFixture(t, false)
	f.svc.opts.MaxParallel = 1
	ctx := context.Background()
	block := make(chan struct{})
	f.runner.block = block
	d, err := f.svc.Create(ctx, appReq("vm1", "vm2"))
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); f.runner.count() == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("no playbook ran")
		}
	}
	if err := f.svc.apps.Delete(ctx, "web"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := f.svc.apps.Register(ctx, "web", "echo another upload", nil, []appstore.File{
			{Name: "other.txt", Content: strings.NewReader("other")}}); err != nil {
			t.Fatal(err)
		}
	}
	close(block)
	d = waitFinished(t, f.svc, d.ID)
	for _, n := range d.Nodes {
		script, _ := os.ReadFile(filepath.Join(n.StageDir, ScriptFile))
		manifest, _ := os.ReadFile(filepath.Join(n.StageDir, ManifestFile))
		if n.Status != model.NodeDeployRunning || string(script) != "docker compose up -d" ||
			string(manifest) != ".aiapp-run.sh\n.env\ndocker-compose.yml\nindex.html\n" {
			t.Errorf("%s %s: script %q, files %q", n.Target.NodeID, n.Status, script, manifest)
		}
	}
	wantStage(t, f, d.ID+"/aws-vm1", d.ID+"/azure-vm2")
}

func TestApplicationReplacedBeforeItsFilesAreReadIsNotDeployed(t *testing.T) {
	f := newFixture(t, false)
	ctx := context.Background()
	req := appReq("vm1")
	p, err := f.svc.resolve(ctx, &req)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(p.appDir, appstore.FilesDir, "index.html"), []byte("other"), 0o600); err != nil {
		t.Fatal(err)
	}
	d := deployed(t, f, req)
	if d.Status != model.NodeDeployFailed || !strings.Contains(d.Nodes[0].Error, "index.html") || f.runner.count() != 0 {
		t.Errorf("deployment = %s: %s with %d playbooks run, want failed naming the file", d.Status, d.Nodes[0].Error, f.runner.count())
	}
}
