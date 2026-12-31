package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/ish-hcc/ai-agent-proto/internal/mcpclient"
	"github.com/ish-hcc/ai-agent-proto/internal/model"
)

// errContentUnread is returned when AI-App could not be asked for the content
// behind an approved request.
var errContentUnread = errors.New("the approved content could not be read from AI-App, send the request again")

// approvalSnapshot is the content behind an approval when it was prepared. The
// preparation names the inference service only, so the applications are kept
// whole: the one the plan names is approved as it was then.
type approvalSnapshot struct {
	Inference *model.ApprovedContent `json:"inference"`
	// Apps holds the digest of every uploaded application version, by appKey.
	Apps map[string]string `json:"apps"`
}

func appKey(name string, version int) string { return fmt.Sprintf("%s/%d", name, version) }

// snapshot reads what the inference service of req and every application
// version consist of now.
func (e *Engine) snapshot(ctx context.Context, nsID string, req *model.NodeDeploymentReq) (*approvalSnapshot, error) {
	inference, err := e.inferenceContent(ctx, nsID, req.Inference)
	if err != nil {
		return nil, err
	}
	apps, err := listAll(ctx, e.app, nsID, toolListApps, map[string]any{}, func(raw json.RawMessage) ([]model.App, model.Page, error) {
		var resp model.AppListResp
		err := decodeRaw(raw, &resp)
		return resp.Apps, resp.Page, err
	})
	if err != nil {
		return nil, contentReadError(err)
	}
	s := &approvalSnapshot{Inference: inference, Apps: map[string]string{}}
	for _, app := range apps {
		for _, v := range app.Versions {
			s.Apps[appKey(app.Name, v.Version)] = model.AppContentDigest(v.Script, v.Files, v.Ports)
		}
	}
	return s, nil
}

// inferenceContent reads what the model, artifact and runtime of an inference
// request stand for now.
func (e *Engine) inferenceContent(ctx context.Context, nsID string, req *model.NodeInferenceReq) (*model.ApprovedContent, error) {
	if err := e.app.Prepare(ctx); err != nil {
		return nil, contentReadError(err)
	}
	var m model.Model
	raw, err := callApp(ctx, e.app, nsID, toolGetModel, map[string]string{"modelId": req.ModelID})
	if err == nil {
		err = decodeRaw(raw, &m)
	}
	if err != nil {
		return nil, contentReadError(err)
	}
	artifact, ok := m.Artifact(req.ArtifactID)
	if !ok {
		return nil, fmt.Errorf("model %s has no artifact %s", req.ModelID, req.ArtifactID)
	}
	var runtimes model.RuntimeProfileListResp
	raw, err = callApp(ctx, e.app, nsID, toolListRuntimes, map[string]any{})
	if err == nil {
		err = decodeRaw(raw, &runtimes)
	}
	if err != nil {
		return nil, contentReadError(err)
	}
	for i := range runtimes.Runtimes {
		if runtimes.Runtimes[i].ID == req.RuntimeID {
			return model.ApprovedInferenceContent(&m, artifact, &runtimes.Runtimes[i]), nil
		}
	}
	return nil, fmt.Errorf("AI-App has no runtime %s", req.RuntimeID)
}

// appContent reads what an application version consists of now.
func (e *Engine) appContent(ctx context.Context, nsID string, req *model.NodeAppReq) (*model.ApprovedContent, error) {
	if err := e.app.Prepare(ctx); err != nil {
		return nil, contentReadError(err)
	}
	var v model.AppVersion
	raw, err := callApp(ctx, e.app, nsID, toolGetApp, map[string]any{"name": req.Name, "version": req.Version})
	if err == nil {
		err = decodeRaw(raw, &v)
	}
	if err != nil {
		return nil, contentReadError(err)
	}
	return model.ApprovedAppContent(v.Script, v.Files, v.Ports), nil
}

func contentReadError(err error) error {
	if errors.Is(err, mcpclient.ErrUnavailable) {
		return errContentUnread
	}
	return err
}

// applyContent is the content a revision deploys. A part that is nil is not
// deployed, because the service of the previous revision goes on.
type applyContent struct {
	inference, app *model.ApprovedContent
}

// approvedContents finds what req may deploy: the content there is now, which
// has to be what the flow was approved with. earlier are the records of the
// flow, newest first, and none for its first revision.
func (s *approvedApplies) approvedContents(ctx context.Context, nsID string, req approvedApplyRequest, earlier []applyRecord) (*applyContent, error) {
	stage, found, err := s.stages.Find(func(r *approvedDeploymentRecord) bool {
		return r.CorrelationID == req.CorrelationID && r.Namespace == nsID
	})
	if err != nil {
		return nil, errors.New("the preparation of the approved deployment could not be read")
	}
	var prepared *approvalSnapshot
	if found {
		prepared = stage.Snapshot
	}
	if len(earlier) == 0 && prepared == nil {
		return nil, errors.New("the deployment was prepared before its content was recorded: stage it again under a new correlationId")
	}

	out := &applyContent{}
	if len(earlier) == 0 || !reusesInference(req, &earlier[0]) {
		if out.inference, err = s.engine.inferenceContent(ctx, nsID, req.Inference.Inference); err != nil {
			return nil, err
		}
		approved, named := approvedInference(req.Inference.Inference, prepared, earlier)
		if len(earlier) > 0 && approved != nil {
			// An upgrade of AI-App changes the runtime image for every
			// deployment, and no request can. The new revision approves it.
			inference := *approved.Inference
			inference.Image, inference.GPUImage = out.inference.Inference.Image, out.inference.Inference.GPUImage
			approved = &model.ApprovedContent{Inference: &inference}
		}
		if err := requireApproved("the model", approved, named, out.inference); err != nil {
			return nil, err
		}
	}
	if out.app, err = s.engine.appContent(ctx, nsID, req.Application.App); err != nil {
		return nil, err
	}
	approved, named := approvedApp(req.Application.App, prepared, earlier)
	if len(earlier) == 0 && !named {
		return nil, fmt.Errorf("version %d of application %s was uploaded after the deployment was prepared: "+
			"stage it again under a new correlationId", req.Application.App.Version, req.Application.App.Name)
	}
	if err := requireApproved("the application", approved, named, out.app); err != nil {
		return nil, err
	}
	return out, nil
}

// requireApproved compares the content of now with the approved one. A name
// the flow uses for the first time in a later revision is approved with that
// revision, as it is now.
func requireApproved(what string, approved *model.ApprovedContent, named bool, now *model.ApprovedContent) error {
	if !named {
		return nil
	}
	if approved == nil {
		return fmt.Errorf("%s was approved before its content was recorded: take its deployment down, if there is one, and stage it again "+
			"under a new correlationId, or approve another version", what)
	}
	if changed := approved.Changed(now); changed != "" {
		return fmt.Errorf("the deployment is not what was approved: %s", changed)
	}
	return nil
}

// approvedInference finds the content the flow last approved for the model and
// artifact of req. named says that the flow named them before.
func approvedInference(req *model.NodeInferenceReq, prepared *approvalSnapshot, earlier []applyRecord) (approved *model.ApprovedContent, named bool) {
	same := func(r *applyRecord) bool {
		other := r.Request.Inference.Inference
		return other != nil && other.ModelID == req.ModelID && other.ArtifactID == req.ArtifactID
	}
	for i := range earlier {
		if !same(&earlier[i]) {
			continue
		}
		named = true
		if sub := earlier[i].InferenceSubmission; sub != nil && sub.Content != nil {
			return sub.Content, true
		}
	}
	if len(earlier) == 0 {
		return prepared.Inference, true
	}
	return nil, named
}

// approvedApp is approvedInference for the application version of req.
func approvedApp(req *model.NodeAppReq, prepared *approvalSnapshot, earlier []applyRecord) (approved *model.ApprovedContent, named bool) {
	for i := range earlier {
		if other := earlier[i].Request.Application.App; other == nil || other.Name != req.Name || other.Version != req.Version {
			continue
		}
		named = true
		if sub := earlier[i].AppSubmission; sub != nil && sub.Content != nil {
			return sub.Content, true
		}
	}
	if prepared != nil {
		if digest, ok := prepared.Apps[appKey(req.Name, req.Version)]; ok {
			return &model.ApprovedContent{App: &model.ApprovedApp{SHA256: digest}}, true
		}
	}
	return nil, named
}

// reusesInference reports whether req leaves the inference service of the
// previous revision running.
func reusesInference(req approvedApplyRequest, previous *applyRecord) bool {
	return previous.Inference.Status == applySucceeded && sameDeployInput(req.Inference, previous.Request.Inference)
}
