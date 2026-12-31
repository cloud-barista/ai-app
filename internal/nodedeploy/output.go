package nodedeploy

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/ish-hcc/ai-agent-proto/internal/model"
)

// The task output of a step is kept apart from the records, in
// <store file without .json>-logs/<deployment id>/<node index>-<step index>.json,
// a JSON list of lines. The store file is written whole at every change of any
// record, and output is by far the largest part of one. A store without a file
// keeps the output in its records.

// outputDirFor is the folder that holds the task output of the store file at
// path.
func outputDirFor(path string) string {
	return strings.TrimSuffix(path, ".json") + "-logs"
}

func (s *Store) outputPath(id string, node, step int) string {
	return filepath.Join(outputDirFor(s.path), id, fmt.Sprintf("%d-%d.json", node, step))
}

// moveOutput writes the task output d holds to its own files and takes it out
// of d, and reports whether it took any. Output that cannot be written stays
// in d. Empty output replaces nothing: a run that was cut off may end without
// the log it had reported before.
func (s *Store) moveOutput(d *model.NodeDeployment) (bool, error) {
	if s.path == "" || !filepath.IsLocal(d.ID) || strings.ContainsAny(d.ID, `/\`) {
		return false, nil
	}
	moved := false
	for i := range d.Nodes {
		for j := range d.Nodes[i].Steps {
			st := &d.Nodes[i].Steps[j]
			if len(st.Output) > 0 {
				raw, err := json.Marshal(st.Output)
				if err != nil {
					return moved, fmt.Errorf("failed to encode task output: %w", err)
				}
				if err := writeFileAtomic(s.outputPath(d.ID, i, j), raw); err != nil {
					return moved, fmt.Errorf("failed to write task output of deployment %s: %w", d.ID, err)
				}
				moved = true
			}
			st.Output = nil
		}
	}
	return moved, nil
}

// GetWithOutput reads a copy of one record with the task output of its steps.
func (s *Store) GetWithOutput(id string) (*model.NodeDeployment, bool, error) {
	s.mu.RLock()
	d, ok := s.records[id]
	if !ok {
		s.mu.RUnlock()
		return nil, false, nil
	}
	out, err := clone(d)
	s.mu.RUnlock()
	if err != nil {
		return nil, true, err
	}
	if s.path == "" {
		return out, true, nil
	}
	for i := range out.Nodes {
		for j := range out.Nodes[i].Steps {
			st := &out.Nodes[i].Steps[j]
			if st.Output != nil {
				continue
			}
			raw, err := os.ReadFile(s.outputPath(id, i, j))
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, true, fmt.Errorf("failed to read task output: %w", err)
			}
			if err := json.Unmarshal(raw, &st.Output); err != nil {
				return nil, true, fmt.Errorf("failed to decode task output %q: %w", s.outputPath(id, i, j), err)
			}
		}
	}
	return out, true, nil
}

// withoutOutput is d with no task output, sharing the rest with d.
func withoutOutput(d *model.NodeDeployment) *model.NodeDeployment {
	out := *d
	out.Nodes = append([]model.NodeDeployResult(nil), d.Nodes...)
	for i := range out.Nodes {
		steps := append([]model.NodeDeployStep(nil), out.Nodes[i].Steps...)
		for j := range steps {
			steps[j].Output = nil
		}
		out.Nodes[i].Steps = steps
	}
	return &out
}
