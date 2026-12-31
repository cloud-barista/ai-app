package nodedeploy

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ish-hcc/ai-agent-proto/internal/model"
	"github.com/ish-hcc/ai-agent-proto/internal/semaphore"
)

// outputOf reads the task output of step of node through a Store.
func outputOf(t *testing.T, s *Store, id string, node, step int) []string {
	t.Helper()
	d, ok, err := s.GetWithOutput(id)
	if err != nil || !ok {
		t.Fatalf("GetWithOutput(%s) = %v, %v", id, ok, err)
	}
	return d.Nodes[node].Steps[step].Output
}

func TestOpenStoreMovesTaskOutputToItsOwnFiles(t *testing.T) {
	d := runningApp("0b5d3c1e-1111-4a00-8000-000000000001", time.Now().UTC(), "vm1", "vm2")
	d.Nodes[0].Steps[0].Output = []string{"first of vm1", "line with \"quotes\"\tand a tab"}
	d.Nodes[1].Steps[1].Output = []string{"last of vm2"}
	raw, err := json.Marshal(storeFile{Version: 2, Deployments: []model.NodeDeployment{d}})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "d.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	for _, open := range []string{"migrated", "reopened"} {
		s, err := OpenStore(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := outputOf(t, s, d.ID, 0, 0); !slices.Equal(got, d.Nodes[0].Steps[0].Output) {
			t.Errorf("%s: output of vm1 = %q", open, got)
		}
		if got := outputOf(t, s, d.ID, 1, 1); !slices.Equal(got, d.Nodes[1].Steps[1].Output) {
			t.Errorf("%s: output of vm2 = %q", open, got)
		}
		if got := outputOf(t, s, d.ID, 0, 1); got != nil {
			t.Errorf("%s: output of a step that had none = %q", open, got)
		}
		if got, _ := s.Get(d.ID); got.Nodes[0].Steps[0].Output != nil || s.List()[0].Nodes[1].Steps[1].Output != nil {
			t.Errorf("%s: Get and List carry task output", open)
		}
	}

	var written storeFile
	raw, _ = os.ReadFile(path)
	if err := json.Unmarshal(raw, &written); err != nil {
		t.Fatal(err)
	}
	if written.Version != 2 || strings.Contains(string(raw), "of vm") {
		t.Errorf("the store file is version %d and holds task output %v, want 2 and none", written.Version, strings.Contains(string(raw), "of vm"))
	}
}

func TestTaskOutputSurvivesARunCutOffAndLaterSteps(t *testing.T) {
	path := filepath.Join(t.TempDir(), "d.json")
	s, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	d := runningApp("0b5d3c1e-1111-4a00-8000-000000000001", time.Now().UTC(), "vm1")
	if err := s.Create(d); err != nil {
		t.Fatal(err)
	}
	set := func(step int, lines []string) {
		t.Helper()
		if err := s.Update(d.ID, func(d *model.NodeDeployment) { d.Nodes[0].Steps[step].Output = lines }); err != nil {
			t.Fatal(err)
		}
	}
	set(1, []string{"a"})
	set(1, []string{"a", "b"})
	set(1, []string{})
	if err := s.Update(d.ID, func(d *model.NodeDeployment) {
		d.Nodes[0].Steps = append(d.Nodes[0].Steps, model.NodeDeployStep{Playbook: PlaybookComposeDown, Output: []string{"down"}})
	}); err != nil {
		t.Fatal(err)
	}
	if got := outputOf(t, s, d.ID, 0, 1); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("output = %q, want the last lines reported", got)
	}
	if got := outputOf(t, s, d.ID, 0, 2); !slices.Equal(got, []string{"down"}) {
		t.Errorf("output of the added step = %q", got)
	}
}

func TestLogsOfARemovedDeploymentHoldEveryPlaybook(t *testing.T) {
	f := newFixture(t, false)
	d := deployed(t, f, modelReq("vm2"))
	if _, err := f.svc.Remove(context.Background(), d.ID); err != nil {
		t.Fatal(err)
	}
	waitRemoved(t, f.svc, d.ID)
	logs, err := f.svc.Logs(context.Background(), d.ID)
	if err != nil {
		t.Fatal(err)
	}
	for i, playbook := range []string{PlaybookInstallDocker, PlaybookComposeUp, PlaybookComposeDown} {
		st := logs.Nodes[0].Steps[i]
		if st.Playbook != playbook || st.Status != semaphore.StatusSuccess || len(st.Output) == 0 || st.Output[0] != "TASK ["+playbook+"]" {
			t.Errorf("step %d = %s %s %q", i, st.Playbook, st.Status, st.Output)
		}
	}
	raw, _ := os.ReadFile(f.store)
	if strings.Contains(string(raw), "TASK [") {
		t.Error("the store file holds task output")
	}
}
