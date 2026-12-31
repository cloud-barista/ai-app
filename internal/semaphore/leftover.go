package semaphore

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// CleanLeftover finishes what Run could not for the run with RunSpec.Name
// runName, because its process was killed or Semaphore did not answer when it
// ended: it stops the task and deletes the inventory and the SSH key
// registered for the run. No run of that name may be in progress. It returns
// the status the task ended with, or "" when Semaphore has no such task.
//
// Only what is named after the run (see resourceName) is touched, and a task
// only when its inventory is: others may use the same Semaphore project, and
// task numbers start over when the Semaphore data is replaced, so the number
// alone does not say whose task it is.
func (c *Client) CleanLeftover(ctx context.Context, runName string, taskID int) (string, error) {
	named, err := runResource(runName)
	if err != nil {
		return "", err
	}
	var projects []Project
	if err := c.Do(ctx, http.MethodGet, "/api/projects", nil, &projects); err != nil {
		return "", fmt.Errorf("failed to list semaphore projects: %w", err)
	}
	projectID := 0
	for _, p := range projects {
		if p.Name == c.project {
			projectID = p.ID
		}
	}
	if projectID == 0 {
		return "", nil
	}

	var listed []Inventory
	if err := c.Do(ctx, http.MethodGet, projectPath(projectID, "inventory"), nil, &listed); err != nil {
		return "", fmt.Errorf("failed to list semaphore inventories: %w", err)
	}
	inventories := map[int]bool{}
	for _, i := range listed {
		if named.MatchString(i.Name) {
			inventories[i.ID] = true
		}
	}

	status := ""
	if len(inventories) > 0 {
		// The run may have started a task its record does not name.
		var tasks []Task
		if err := c.Do(ctx, http.MethodGet, projectPath(projectID, "tasks/last"), nil, &tasks); err != nil {
			return "", fmt.Errorf("failed to list semaphore tasks: %w", err)
		}
		ids := []int{}
		for _, t := range tasks {
			if t.ID != taskID && inventories[t.InventoryID] && !IsFinished(t.Status) {
				ids = append(ids, t.ID)
			}
		}
		if taskID != 0 {
			ids = append(ids, taskID)
		}
		for _, id := range ids {
			if status, err = c.endTask(ctx, projectID, id, inventories); err != nil {
				return "", err
			}
		}
	}

	for id := range inventories {
		if err := c.DeleteInventory(ctx, projectID, id); err != nil {
			return status, err
		}
	}
	var keys []AccessKey
	if err := c.Do(ctx, http.MethodGet, projectPath(projectID, "keys"), nil, &keys); err != nil {
		return status, fmt.Errorf("failed to list semaphore keys: %w", err)
	}
	for _, k := range keys {
		if named.MatchString(k.Name) {
			if err := c.DeleteKey(ctx, projectID, k.ID); err != nil {
				return status, err
			}
		}
	}
	return status, nil
}

// endTask stops a task that uses one of inventories and waits for its end. It
// returns the final status, or "" for a task that is missing or uses another.
func (c *Client) endTask(ctx context.Context, projectID, taskID int, inventories map[int]bool) (string, error) {
	task, err := c.GetTask(ctx, projectID, taskID)
	// v2.12.17 answers 400 for a task it does not have.
	if code := StatusCode(err); code == http.StatusBadRequest || code == http.StatusNotFound {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !inventories[task.InventoryID] {
		return "", nil
	}
	if !IsFinished(task.Status) {
		if err := c.StopTask(ctx, projectID, taskID); err != nil {
			return "", err
		}
	}
	interval := c.pollInterval
	if interval <= 0 || interval > time.Second {
		interval = time.Second
	}
	for !IsFinished(task.Status) {
		select {
		case <-ctx.Done():
			return "", fmt.Errorf("semaphore task %d is still %s: %w", taskID, task.Status, ctx.Err())
		case <-time.After(interval):
		}
		if task, err = c.GetTask(ctx, projectID, taskID); err != nil {
			return "", err
		}
	}
	return task.Status, nil
}

// runResource matches the names resourceName gives a run.
func runResource(runName string) (*regexp.Regexp, error) {
	name, err := resourceName(runName)
	if err != nil {
		return nil, err
	}
	base := name[:strings.LastIndexByte(name, '-')+1]
	return regexp.Compile("^" + regexp.QuoteMeta(base) + "[0-9a-f]{8}$")
}
