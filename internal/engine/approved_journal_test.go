package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ish-hcc/ai-agent-proto/internal/model"
	"github.com/ish-hcc/ai-agent-proto/internal/tools"
)

// approvals is the approval MCP server of an engine over a live AI-App, with
// the inference of the flows staged before.
type approvals struct {
	t        *testing.T
	app      *fakeApp
	dir      string
	live     *Engine
	registry *tools.Registry
}

func newApprovals(t *testing.T, flows ...string) *approvals {
	t.Helper()
	a := &approvals{t: t, app: &fakeApp{}, dir: t.TempDir()}
	dry, _ := newEngine(t, &fakeApp{dryRun: true})
	dry.approvedApp = dry.app
	stage, err := NewApprovedDeploymentTools(a.dir, dry, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, flow := range flows {
		body, _ := json.Marshal(approvedDeploymentRequest{CorrelationID: flow, Revision: 1, Deployment: modelRequest("vm1")})
		got, err := stage.Call(context.Background(), "etri", "stage_approved_deployment", body)
		if err != nil || got.(approvedDeploymentReceipt).Status != "blocked" {
			t.Fatalf("stage %s = %+v, %v", flow, got, err)
		}
	}
	a.start()
	return a
}

// start starts the engine over the live AI-App, again after a stop.
func (a *approvals) start() {
	a.t.Helper()
	a.live, _ = newEngine(a.t, a.app)
	a.live.approvedApp = a.live.app
	ctx, cancel := context.WithCancel(context.Background())
	a.t.Cleanup(cancel)
	var err error
	if a.registry, err = NewApprovedDeploymentTools(a.dir, a.live, ctx); err != nil {
		a.t.Fatal(err)
	}
}

func (a *approvals) request(flow string, revision, appVersion int) approvedApplyRequest {
	app := appRequest(appVersion, "vm1")
	app.App.Env = nil
	app.App.InferenceBinding = &model.NodeInferenceBinding{BaseURLEnv: "MODEL_BASE_URL"}
	return approvedApplyRequest{CorrelationID: flow, Revision: revision, PreviousRevision: revision - 1,
		Inference: modelRequest("vm1"), Application: app}
}

// apply sends req and waits until the revision settled.
func (a *approvals) apply(req approvedApplyRequest) (applyReceipt, error) {
	a.t.Helper()
	body, _ := json.Marshal(req)
	if _, err := a.registry.Call(context.Background(), "etri", "apply_approved_revision", body); err != nil {
		return applyReceipt{}, err
	}
	query, _ := json.Marshal(map[string]any{"correlationId": req.CorrelationID, "revision": req.Revision})
	for range 500 {
		got, err := a.registry.Call(context.Background(), "etri", "get_applied_revision", query)
		if err != nil {
			a.t.Fatal(err)
		}
		if receipt := got.(applyReceipt); receipt.Status != applyQueued {
			return receipt, nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	a.t.Fatal("the apply did not settle")
	return applyReceipt{}, nil
}

func (a *approvals) created() int {
	a.app.mu.Lock()
	defer a.app.mu.Unlock()
	return a.app.created
}

func (a *approvals) journal() string { return filepath.Join(a.dir, "apply", "runs.jsonl") }

func (a *approvals) edit(change func([]byte) []byte) {
	a.t.Helper()
	content, err := os.ReadFile(a.journal())
	if err == nil {
		err = os.WriteFile(a.journal(), change(content), 0o600)
	}
	if err != nil {
		a.t.Fatal(err)
	}
}

func TestApplyWithADamagedJournalDeploysNothingTwice(t *testing.T) {
	a := newApprovals(t, "flow-1", "flow-2")
	first, err := a.apply(a.request("flow-1", 1, 1))
	if err != nil || first.Status != applySucceeded || a.created() != 2 {
		t.Fatalf("apply = %+v, %v with %d deployments", first, err, a.created())
	}

	// The record of the end was cut short: the one before it has the same
	// deployment IDs, so the flow goes on.
	a.edit(func(b []byte) []byte { return b[:bytes.LastIndexByte(b[:len(b)-1], '\n')+100] })
	again, err := a.apply(a.request("flow-1", 1, 1))
	if err != nil || again.Status != applySucceeded || a.created() != 2 ||
		again.Inference.DeploymentID != first.Inference.DeploymentID || again.Application.DeploymentID != first.Application.DeploymentID {
		t.Fatalf("apply after a torn record = %+v, %v with %d deployments, want the ones of %+v", again, err, a.created(), first)
	}

	for name, line := range map[string]string{
		"a later revision":             `{"correlationId":"flow-1","revision":2,"previousRevision":1,"nsId":"et` + "\n",
		"nothing readable":             "\x00\x00\x00\n",
		"cut before the revision":      `{"correlationId":"flow-1","rev` + "\n",
		"another record behind a tear": `{"corr{"correlationId":"flow-9","revision":1,"previousRevision":0,` + "\n",
	} {
		a.edit(func(b []byte) []byte { return append(b, line...) })
		_, err := a.apply(a.request("flow-1", 2, 2))
		if err == nil || !strings.Contains(err.Error(), "is damaged") || !strings.Contains(err.Error(), a.journal()) || a.created() != 2 {
			t.Errorf("%s: apply = %v with %d deployments, want the damaged line named", name, err, a.created())
		}
		a.edit(func(b []byte) []byte { return bytes.TrimSuffix(b, []byte(line)) })
	}

	// A damaged record of another flow does not hold this one up, but the
	// other one is not started from the beginning.
	a.edit(func(b []byte) []byte {
		return append(b, `{"correlationId":"flow-2","revision":1,"previousRevision":0,"nsId":"et`+"\n"...)
	})
	if _, err := a.apply(a.request("flow-2", 1, 1)); err == nil || !strings.Contains(err.Error(), "is damaged") {
		t.Errorf("apply of the flow with the damaged record = %v", err)
	}
	next, err := a.apply(a.request("flow-1", 2, 2))
	if err != nil || next.Status != applySucceeded || a.created() != 3 {
		t.Errorf("next revision = %+v, %v with %d deployments, want one more", next, err, a.created())
	}
}

func TestStageWithADamagedJournalIsNotStartedAgain(t *testing.T) {
	dir := t.TempDir()
	app := &fakeApp{dryRun: true}
	e, _ := newEngine(t, app)
	registry, err := NewApprovedDeploymentTools(dir, e, nil)
	if err != nil {
		t.Fatal(err)
	}
	line := `{"correlationId":"flow-1","revision":1,"nsId":"etri","tar`
	if err := os.WriteFile(filepath.Join(dir, "runs.jsonl"), []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	for flow, refused := range map[string]bool{"flow-1": true, "flow-2": false} {
		body, _ := json.Marshal(approvedDeploymentRequest{CorrelationID: flow, Revision: 1, Deployment: modelRequest("vm1")})
		_, err := registry.Call(context.Background(), "etri", "stage_approved_deployment", body)
		if (err != nil && strings.Contains(err.Error(), "is damaged")) != refused {
			t.Errorf("stage %s = %v, refused want %v", flow, err, refused)
		}
	}
	if app.count(toolCreateDeployment) != 1 {
		t.Errorf("%d dry runs created, want the one of flow-2", app.count(toolCreateDeployment))
	}
}

func TestArchivedRunKeepsTheEndOfTheTaskOutput(t *testing.T) {
	long := strings.Repeat("é", archivedLogLineSize)
	var lines []string
	for range 5000 {
		lines = append(lines, long)
	}
	logs := model.NodeDeploymentLogs{ID: "dep-1", Nodes: []model.NodeDeployNodeLogs{
		{Steps: []model.NodeDeployStep{{Playbook: "a", Output: append(lines, "last")}, {Playbook: "b", Output: []string{"short"}}}}}}
	raw, _ := json.Marshal(logs)
	run := Run{Steps: []Step{{Tool: toolGetDeploymentLogs, Output: raw}, {Tool: toolGetDeployment, Output: raw}}}

	kept := archived(run)
	if !bytes.Equal(run.Steps[0].Output, raw) || !bytes.Equal(kept.Steps[1].Output, raw) {
		t.Error("the run returned to the caller, or another step, was cut")
	}
	var got model.NodeDeploymentLogs
	if err := json.Unmarshal(kept.Steps[0].Output, &got); err != nil {
		t.Fatal(err)
	}
	output := got.Nodes[0].Steps[0].Output
	if len(output) != archivedLogLines || output[len(output)-1] != "last" || len(output[0]) > archivedLogLineSize+3 ||
		!strings.HasPrefix(output[0], "éé") || got.Nodes[0].Steps[1].Output[0] != "short" {
		t.Errorf("kept %d lines ending in %q, want the last %d", len(output), output[len(output)-1], archivedLogLines)
	}
}
