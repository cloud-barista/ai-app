package nodedeploy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/ish-hcc/ai-agent-proto/internal/model"
)

// checkApprovedContent refuses an approved submission whose model, runtime or
// application is not the one that was approved. An inference service is
// rendered from the same copies of p that are compared here. The files of an
// application are compared again once they are in the stage folder; see
// checkStagedApp.
func (s *Service) checkApprovedContent(ctx context.Context, req *model.NodeDeploymentReq, p *plan) error {
	if req.Submission == nil {
		return nil
	}
	if req.Submission.Content == nil {
		return &model.ValidationError{Message: "the submission does not say what content was approved; prepare the deployment again"}
	}
	var now *model.ApprovedContent
	if req.Type == model.NodeDeployTypeApp {
		v, err := s.apps.GetVersion(ctx, req.App.Name, req.App.Version)
		if err != nil {
			return err
		}
		now = model.ApprovedAppContent(v.Script, v.Files, v.Ports)
	} else {
		now = model.ApprovedInferenceContent(p.model, p.artifact, p.runtime)
	}
	return contentError(req.Submission.Content, now)
}

// checkStagedApp compares the application files placed in dir with the
// approved ones, so that what a node receives is what was approved whatever
// happened to the application store meanwhile. It comes before anything else
// is written to dir.
func checkStagedApp(dir string, req *model.NodeDeploymentReq, ports []int) error {
	if req.Submission == nil {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("failed to read stage folder %q: %w", dir, err)
	}
	var files []model.AppFile
	var script string
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		if entry.Name() == ScriptFile {
			content, err := os.ReadFile(path)
			if err != nil {
				return fmt.Errorf("failed to read stage file %q: %w", path, err)
			}
			script = string(content)
			continue
		}
		sum, err := fileSHA256(path)
		if err != nil {
			return err
		}
		files = append(files, model.AppFile{Name: entry.Name(), SHA256: sum})
	}
	return contentError(req.Submission.Content, model.ApprovedAppContent(script, files, ports))
}

func contentError(approved, now *model.ApprovedContent) error {
	if changed := approved.Changed(now); changed != "" {
		return &model.ValidationError{Message: "the deployment is not what was approved: " + changed}
	}
	return nil
}

func fileSHA256(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("failed to read stage file %q: %w", path, err)
	}
	defer func() { _ = file.Close() }()
	digest := sha256.New()
	if _, err := io.Copy(digest, file); err != nil {
		return "", fmt.Errorf("failed to read stage file %q: %w", path, err)
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}
