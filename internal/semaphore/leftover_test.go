package semaphore

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ish-hcc/ai-agent-proto/internal/config"
)

// withTaskInventory answers a task with the inventory it was started with, and
// tasks/last, as v2.12.17 does and fakeSemaphore does not.
func withTaskInventory(fake *fakeSemaphore, inventoryID *int) http.Handler {
	task := regexp.MustCompile(`/tasks/\d+$`)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if path, ok := strings.CutSuffix(r.URL.Path, "/tasks/last"); ok {
			r.URL.Path = path + "/tasks"
		}
		if r.Method != http.MethodGet || !task.MatchString(r.URL.Path) {
			fake.ServeHTTP(w, r)
			return
		}
		rec := httptest.NewRecorder()
		fake.ServeHTTP(rec, r)
		body := map[string]any{}
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		body["inventory_id"] = *inventoryID
		writeJSON(w, rec.Code, body)
	})
}

func TestCleanLeftoverEndsTheTaskAndDeletesItsKey(t *testing.T) {
	const run = "0b5d3c1e-aws-vm1"
	for name, c := range map[string]struct {
		status  string
		runName string
		// noTask leaves the task number out of the call, noInventory deletes
		// the inventory before it.
		noTask, noInventory bool
		want                string
		stopped             bool
		left                int
	}{
		"running":              {status: StatusRunning, runName: run, want: StatusStopped, stopped: true},
		"task not recorded":    {status: StatusRunning, runName: run, noTask: true, want: StatusStopped, stopped: true},
		"ended by itself":      {status: StatusSuccess, runName: run, want: StatusSuccess},
		"only the key left":    {status: StatusSuccess, runName: run, noInventory: true},
		"of another node":      {status: StatusRunning, runName: run + "0", left: 1},
		"of another Semaphore": {status: StatusRunning, runName: "9999aaaa-aws-vm1", left: 1},
	} {
		t.Run(name, func(t *testing.T) {
			fake := newFakeSemaphore()
			fake.statuses = []string{c.status}
			var inventoryID int
			srv := httptest.NewServer(withTaskInventory(fake, &inventoryID))
			t.Cleanup(srv.Close)
			client := NewClient(config.SemaphoreConfig{URL: srv.URL, Username: "admin", Password: "pw", Project: "aiapp",
				PlaybookDir: "/ansible", PollInterval: 5 * time.Millisecond})
			ctx := context.Background()
			projectID, templateID, err := client.setup(ctx, "compose-up.yml")
			if err != nil {
				t.Fatal(err)
			}
			resource, err := resourceName(c.runName)
			if err != nil {
				t.Fatal(err)
			}
			keyID, err := client.CreateSSHKey(ctx, projectID, resource, "cb-user", testKey)
			if err != nil {
				t.Fatal(err)
			}
			inventoryID, err = client.CreateInventory(ctx, projectID, resource, "x", keyID)
			if err != nil {
				t.Fatal(err)
			}
			task, err := client.StartTask(ctx, projectID, templateID, inventoryID, nil)
			if err != nil {
				t.Fatal(err)
			}
			if c.noTask {
				task.ID = 0
			}
			if c.noInventory {
				if err := client.DeleteInventory(ctx, projectID, inventoryID); err != nil {
					t.Fatal(err)
				}
			}

			got, err := client.CleanLeftover(ctx, run, task.ID)
			if err != nil || got != c.want {
				t.Errorf("CleanLeftover = %q, %v, want %q", got, err, c.want)
			}
			if fake.stopped != c.stopped {
				t.Errorf("stopped = %v, want %v", fake.stopped, c.stopped)
			}
			if fake.count("keys") != c.left || fake.count("inventory") != c.left {
				t.Errorf("%d keys and %d inventories of the run left, want %d", fake.count("keys"), fake.count("inventory"), c.left)
			}
			if got, err := client.CleanLeftover(ctx, run, 999999); got != "" || err != nil {
				t.Errorf("a task Semaphore does not have = %q, %v, want nothing", got, err)
			}
		})
	}
}
