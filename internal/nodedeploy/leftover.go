package nodedeploy

import (
	"context"
	"fmt"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/ish-hcc/ai-agent-proto/internal/model"
	"github.com/ish-hcc/ai-agent-proto/internal/semaphore"
)

// leftoverTimeout bounds cleaning up after a previous process on one node.
const leftoverTimeout = 2 * time.Minute

// leftoverInterval is the wait before a failure is tried again, since Semaphore
// may start after this service. Tests shorten it.
var leftoverInterval = 5 * time.Second

// leftoverCleaner is a Runner that can finish the clean up of a run of a
// previous process. *semaphore.Client implements it.
type leftoverCleaner interface {
	CleanLeftover(ctx context.Context, runName string, taskID int) (string, error)
}

// leftover is a step whose run was not cleaned up in Semaphore.
type leftover struct {
	id         string
	node, step int
	taskID     int
	playbook   string
	runName    string
}

// runName names the Semaphore run of a playbook of deployment id on a node.
func runName(id, playbook, csp, nodeID string) string {
	if playbook == PlaybookComposeDown {
		return shortID(id) + "-down-" + csp + "-" + nodeID
	}
	return shortID(id) + "-" + csp + "-" + nodeID
}

// cleanLeftovers finishes, in the background, the runs a previous process left
// in Semaphore: those it was killed in, which have no end, and those whose task
// or SSH key it could not remove, which have cleanup errors. A run that cannot
// be cleaned up now keeps its record as it is, for the next start.
//
// The locks that keep two deployments off a node are gone with that process,
// so the placement of each run is locked again until its task ended, and a
// redeploy waits instead of running into it.
func (s *Service) cleanLeftovers() {
	cleaner, ok := s.runner.(leftoverCleaner)
	if !ok || s.opts.DryRun {
		return
	}
	found := make(map[string][]leftover)
	for _, d := range s.store.List() {
		place, err := placementFor(&d.Request)
		if err != nil {
			continue
		}
		for i, n := range d.Nodes {
			if n.Node == nil {
				continue
			}
			for j, st := range n.Steps {
				if st.FinishedAt == nil || len(st.CleanupErrors) > 0 {
					key := n.Target.Key() + " " + place.WorkKey
					found[key] = append(found[key], leftover{
						id: d.ID, node: i, step: j, taskID: st.TaskID, playbook: st.Playbook,
						runName: runName(d.ID, st.Playbook, n.Node.CSP, n.Target.NodeID),
					})
				}
			}
		}
	}
	for key, list := range found {
		unlock, err := s.locks.lock(s.ctx, key)
		if err != nil {
			return
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			defer unlock()
			ctx, cancel := context.WithTimeout(s.ctx, leftoverTimeout)
			defer cancel()
			for _, l := range list {
				s.cleanLeftover(ctx, cleaner, l)
			}
		}()
	}
}

func (s *Service) cleanLeftover(ctx context.Context, cleaner leftoverCleaner, l leftover) {
	logger := log.With().Str("deploymentId", l.id).Str("run", l.runName).Int("task", l.taskID).Str("playbook", l.playbook).Logger()
	status := ""
	for {
		ended, err := cleaner.CleanLeftover(ctx, l.runName, l.taskID)
		if ended != "" {
			status = ended
		}
		if err == nil {
			now := time.Now().UTC()
			s.updateNode(l.id, l.node, func(n *model.NodeDeployResult) {
				st := &n.Steps[l.step]
				st.CleanupErrors = nil
				if st.FinishedAt == nil {
					st.FinishedAt = &now
				}
				if status != "" && !semaphore.IsFinished(st.Status) {
					st.Status = status
					addNote(n, fmt.Sprintf("%s was not followed to its end when the service stopped; its task ended %s", l.playbook, status))
				}
			})
			logger.Info().Str("status", status).Msg("Cleaned up a Semaphore run left by a previous start")
			return
		}
		logger.Warn().Str("error", err.Error()).Msg("Failed to clean up a Semaphore run left by a previous start")
		select {
		case <-ctx.Done():
			return
		case <-time.After(leftoverInterval):
		}
	}
}
