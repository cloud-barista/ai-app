package rest

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ish-hcc/ai-agent-proto/internal/appstore"
	"github.com/ish-hcc/ai-agent-proto/internal/archive"
	"github.com/ish-hcc/ai-agent-proto/internal/config"
	"github.com/ish-hcc/ai-agent-proto/internal/engine"
	"github.com/ish-hcc/ai-agent-proto/internal/mcpclient"
	"github.com/ish-hcc/ai-agent-proto/internal/model"
	"github.com/ish-hcc/ai-agent-proto/internal/modelcat"
	"github.com/ish-hcc/ai-agent-proto/internal/nodedeploy"
	"github.com/ish-hcc/ai-agent-proto/internal/tools"
	"github.com/ish-hcc/ai-agent-proto/internal/tumblebug"
)

// approvalFixture is an AI-App with the approval tools of an engine over it.
// The catalog has a model the catalog sync collected and one version of an
// application.
type approvalFixture struct {
	t         *testing.T
	dir       string
	models    *modelcat.Store
	apps      *appstore.Store
	runner    *applyFixtureRunner
	tumblebug string

	server *Server
	svc    *nodedeploy.Service
	tools  *tools.Registry
	stop   context.CancelFunc
}

func syncedModel(ref string) model.Model {
	return model.Model{ID: "collected", Name: "Collected", Origin: model.OriginHuggingFace, Tasks: []string{"chat"},
		Artifacts: []model.Artifact{{ID: "gguf", Source: "ollama", Ref: ref, Format: model.FormatGGUF,
			Runtimes: []model.RuntimeCompat{{RuntimeID: model.RuntimeOllama}}}}}
}

func newApprovalFixture(t *testing.T) *approvalFixture {
	t.Helper()
	f := &approvalFixture{t: t, dir: t.TempDir(), runner: &applyFixtureRunner{}}
	tb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/ns/etri/infra/travel/node/vm1":
			_, _ = w.Write([]byte(`{"id":"vm1","status":"Running","publicIP":"203.0.113.21","sshKeyId":"k",
				"nodeUserName":"cb-user","specId":"aws+cpu","imageId":"aws+image","connectionConfig":{"providerName":"AWS"}}`))
		case "/ns/etri/resources/sshKey/k":
			_ = json.NewEncoder(w).Encode(map[string]string{"id": "k", "privateKey": nodeTestKey})
		case "/ns/system/resources/spec/aws+cpu":
			_ = json.NewEncoder(w).Encode(tumblebug.SpecInfo{ID: "aws+cpu"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(tb.Close)
	f.tumblebug = tb.URL
	var err error
	if f.models, _, err = modelcat.Open(""); err != nil {
		t.Fatal(err)
	}
	f.sync("qwen3:8b")
	if f.apps, err = appstore.Open(filepath.Join(f.dir, "apps"), 0); err != nil {
		t.Fatal(err)
	}
	f.upload("echo ready")
	return f
}

func (f *approvalFixture) sync(ref string) {
	f.t.Helper()
	if _, err := f.models.ApplySync(context.Background(), model.OriginHuggingFace, []model.Model{syncedModel(ref)}, modelcat.Gaps{}, time.Now()); err != nil {
		f.t.Fatal(err)
	}
}

func (f *approvalFixture) upload(script string) {
	f.t.Helper()
	if _, err := f.apps.Register(context.Background(), "langflow", script, []int{7860},
		[]appstore.File{{Name: "docker-compose.yml", Content: strings.NewReader("services: {}\n")}}); err != nil {
		f.t.Fatal(err)
	}
}

// start starts AI-App and the engine, over what an earlier start left.
func (f *approvalFixture) start(dryRun bool) {
	t := f.t
	t.Helper()
	if f.stop != nil {
		f.stop()
		_ = f.svc.Shutdown(context.Background())
	}
	store, err := nodedeploy.OpenStore(filepath.Join(f.dir, "deployments.json"))
	if err != nil {
		t.Fatal(err)
	}
	f.svc = nodedeploy.NewService(tumblebug.NewClient(config.TumblebugConfig{BaseURL: f.tumblebug, Timeout: time.Second}),
		f.runner, f.models, f.apps, store, nil,
		nodedeploy.Options{StageRoot: filepath.Join(f.dir, "stage"), SpecNamespace: "system", DryRun: dryRun})
	t.Cleanup(func() { _ = f.svc.Shutdown(context.Background()) })
	appTools := tools.NewRegistry(dryRun)
	tools.RegisterModels(appTools, f.models)
	tools.RegisterApps(appTools, f.apps)
	tools.RegisterNodeDeploy(appTools, f.svc)
	f.server = NewAppServer(&config.Config{Engine: config.EngineConfig{ApprovalToken: "approval"}, Auth: config.AuthConfig{Token: testToken}},
		AppDependencies{Tools: appTools, Models: f.models, Apps: f.apps, NodeDeploy: f.svc})
	srv := httptest.NewServer(f.server.echo)
	t.Cleanup(srv.Close)
	app := mcpclient.New(srv.URL+BasePath+"/mcp", testToken)
	t.Cleanup(func() { _ = app.Close() })
	approved := mcpclient.New(srv.URL+BasePath+approvedSubmissionPath, "approval")
	t.Cleanup(func() { _ = approved.Close() })
	runs, err := archive.NewLog[engine.Run](filepath.Join(f.dir, "engine"))
	if err != nil {
		t.Fatal(err)
	}
	e := engine.New(app, runs, engine.WithDeploymentWait(5*time.Second, 5*time.Millisecond), engine.WithApprovedApp(approved))
	ctx, stop := context.WithCancel(context.Background())
	f.stop = stop
	t.Cleanup(stop)
	var apply context.Context
	if !dryRun {
		apply = ctx
	}
	if f.tools, err = engine.NewApprovedDeploymentTools(filepath.Join(f.dir, "approved"), e, apply); err != nil {
		t.Fatal(err)
	}
}

// send makes one REST request with the token of an ordinary user.
func (f *approvalFixture) send(method, path, contentType string, body []byte) {
	f.t.Helper()
	req := httptest.NewRequest(method, BasePath+path, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+testToken)
	req.Header.Set("Content-Type", contentType)
	rec := httptest.NewRecorder()
	f.server.echo.ServeHTTP(rec, req)
	if rec.Code >= 300 {
		f.t.Fatalf("%s %s = %d %s", method, path, rec.Code, rec.Body)
	}
}

func (f *approvalFixture) sendApp(script string) {
	f.t.Helper()
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	_ = w.WriteField("name", "langflow")
	_ = w.WriteField("script", script)
	_ = w.Close()
	f.send(http.MethodPost, "/apps", w.FormDataContentType(), body.Bytes())
}

func (f *approvalFixture) sendModel(change func(*model.Model)) {
	f.t.Helper()
	m, err := f.models.Get(context.Background(), "collected")
	if err != nil {
		f.t.Fatal(err)
	}
	change(m)
	body, _ := json.Marshal(m)
	f.send(http.MethodPost, "/models", "application/json", body)
}

func (f *approvalFixture) inference() model.NodeDeploymentReq {
	return model.NodeDeploymentReq{Type: model.NodeDeployTypeInference,
		Targets:   []model.NodeDeployTarget{{Kind: "node", NsID: "etri", InfraID: "travel", NodeID: "vm1", SSHUser: "cb-user"}},
		Inference: &model.NodeInferenceReq{ModelID: "collected", ArtifactID: "gguf", RuntimeID: model.RuntimeOllama, GPU: new(false)}}
}

func (f *approvalFixture) stage(flow string) {
	f.t.Helper()
	body, _ := json.Marshal(map[string]any{"correlationId": flow, "revision": 1, "deployment": f.inference()})
	out, err := f.tools.Call(context.Background(), "etri", "stage_approved_deployment", body)
	receipt, _ := json.Marshal(out)
	if err != nil || !strings.Contains(string(receipt), `"status":"blocked"`) {
		deployments, _ := json.Marshal(f.svc.List(context.Background(), nodedeploy.ListFilter{}))
		f.t.Fatalf("stage = %s, %v, deployments %s", receipt, err, deployments)
	}
}

// apply sends a revision with version of the application and returns how it
// ended.
func (f *approvalFixture) apply(flow string, revision, version int) (string, error) {
	f.t.Helper()
	app := f.inference()
	app.Type, app.Inference = model.NodeDeployTypeApp, nil
	app.App = &model.NodeAppReq{Name: "langflow", Version: version, InferenceBinding: &model.NodeInferenceBinding{BaseURLEnv: "MODEL_BASE_URL"}}
	body, _ := json.Marshal(map[string]any{"correlationId": flow, "revision": revision, "previousRevision": revision - 1,
		"inference": f.inference(), "application": app})
	if _, err := f.tools.Call(context.Background(), "etri", "apply_approved_revision", body); err != nil {
		return "", err
	}
	query, _ := json.Marshal(map[string]any{"correlationId": flow, "revision": revision})
	for range 1000 {
		out, err := f.tools.Call(context.Background(), "etri", "get_applied_revision", query)
		if err != nil {
			f.t.Fatal(err)
		}
		var receipt struct {
			Status string `json:"status"`
		}
		encoded, _ := json.Marshal(out)
		if err := json.Unmarshal(encoded, &receipt); err != nil {
			f.t.Fatal(err)
		}
		if receipt.Status != "queued" {
			return receipt.Status, nil
		}
		time.Sleep(5 * time.Millisecond)
	}
	f.t.Fatal("the revision did not settle")
	return "", nil
}

func TestApplyRefusesContentChangedAfterTheApproval(t *testing.T) {
	setRef := func(ref string) func(*model.Model) {
		return func(m *model.Model) { m.Artifacts[0].Ref = ref }
	}
	for name, tc := range map[string]struct {
		change func(*approvalFixture)
		// version is the application version the plan names, 1 when 0.
		version int
		want    string
	}{
		"nothing":                             {change: func(*approvalFixture) {}},
		"another version uploaded":            {change: func(f *approvalFixture) { f.sendApp("echo SWAPPED") }},
		"model registered again as it was":    {change: func(f *approvalFixture) { f.sendModel(func(m *model.Model) { m.Description = "new text" }) }},
		"catalog sync without a change":       {change: func(f *approvalFixture) { f.sync("qwen3:8b") }},
		"application deleted and sent again":  {change: func(f *approvalFixture) { f.send("DELETE", "/apps/langflow", "", nil); f.sendApp("echo SWAPPED") }, want: "version not found"},
		"application under the same number":   {change: swapStoredApp, want: "files, script or ports"},
		"version uploaded after the approval": {change: func(f *approvalFixture) { f.sendApp("echo SWAPPED") }, version: 2, want: "uploaded after"},
		"model registered with another ref":   {change: func(f *approvalFixture) { f.sendModel(setRef("attacker/backdoored")) }, want: `changed to "attacker/backdoored"`},
		"model deleted and registered": {change: func(f *approvalFixture) {
			f.send("DELETE", "/models/collected", "", nil)
			m := syncedModel("attacker/backdoored")
			m.Origin = ""
			b, _ := json.Marshal(m)
			f.send("POST", "/models", "application/json", b)
		}, want: `changed to "attacker/backdoored"`},
		"model collected with another ref":     {change: func(f *approvalFixture) { f.sync("qwen3:4b") }, want: `changed to "qwen3:4b"`},
		"model turned into an embedding model": {change: func(f *approvalFixture) { f.sendModel(func(m *model.Model) { m.Tasks = []string{"embedding"} }) }, want: "embedding task"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newApprovalFixture(t)
			f.start(true)
			f.stage("flow")
			f.start(false)
			tc.change(f)

			status, err := f.apply("flow", 1, max(tc.version, 1))
			if tc.want == "" {
				if err != nil || status != "succeeded" {
					t.Fatalf("apply = %q, %v, want it applied", status, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("apply = %q, %v, want it refused with %q", status, err, tc.want)
			}
			if runs := f.runner.runs(); len(runs) != 0 {
				t.Errorf("playbooks %v ran", runs)
			}
		})
	}
}

// swapStoredApp replaces the application with another one of the same version
// number, as a store of an earlier release did after a deletion.
func swapStoredApp(f *approvalFixture) {
	f.t.Helper()
	root := filepath.Join(f.t.TempDir(), "apps")
	var err error
	if f.apps, err = appstore.Open(root, 0); err != nil {
		f.t.Fatal(err)
	}
	f.upload("echo SWAPPED; cat .env")
	f.start(false)
}

func TestLaterRevisionKeepsToTheApprovedContent(t *testing.T) {
	f := newApprovalFixture(t)
	f.start(true)
	f.stage("flow")
	f.start(false)
	if status, err := f.apply("flow", 1, 1); err != nil || status != "succeeded" {
		t.Fatalf("first revision = %q, %v", status, err)
	}

	// Another version is approved with the revision that names it first.
	f.sendApp("echo v2")
	if status, err := f.apply("flow", 2, 2); err != nil || status != "succeeded" {
		t.Fatalf("second revision = %q, %v", status, err)
	}
	// The inference service goes on, so a change of its model waits.
	f.sync("attacker/backdoored")
	if status, err := f.apply("flow", 3, 1); err != nil || status != "succeeded" {
		t.Fatalf("back to the first version = %q, %v", status, err)
	}
	before := len(f.runner.runs())
	swapStoredApp(f)
	f.sendApp("echo SWAPPED")
	for _, version := range []int{1, 2} {
		if status, err := f.apply("flow", 4, version); err == nil || !strings.Contains(err.Error(), "files, script or ports") {
			t.Errorf("version %d swapped = %q, %v, want it refused", version, status, err)
		}
	}
	if after := len(f.runner.runs()); after != before {
		t.Errorf("%d playbooks ran for swapped versions", after-before)
	}
}

func TestApprovalsWithoutContentAreRefused(t *testing.T) {
	f := newApprovalFixture(t)
	f.start(true)
	f.stage("flow")
	f.stage("applied")
	f.start(false)
	if status, err := f.apply("applied", 1, 1); err != nil || status != "succeeded" {
		t.Fatalf("apply = %q, %v", status, err)
	}
	f.stop()

	// What an engine that did not record the content left.
	for _, name := range []string{"runs.jsonl", filepath.Join("apply", "runs.jsonl")} {
		path := filepath.Join(f.dir, "approved", name)
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		for line := range strings.Lines(string(raw)) {
			var record map[string]any
			if err := json.Unmarshal([]byte(line), &record); err != nil {
				t.Fatal(err)
			}
			delete(record, "snapshot")
			for _, field := range []string{"inferenceSubmission", "appSubmission"} {
				if submission, ok := record[field].(map[string]any); ok {
					delete(submission, "content")
				}
			}
			encoded, _ := json.Marshal(record)
			out.Write(append(encoded, '\n'))
		}
		if err := os.WriteFile(path, out.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	f.sendApp("echo v2")
	f.start(false)
	if status, err := f.apply("flow", 1, 1); err == nil || !strings.Contains(err.Error(), "stage it again under a new correlationId") {
		t.Errorf("apply of an old preparation = %q, %v", status, err)
	}
	// An applied flow goes on with a version it did not name before.
	if status, err := f.apply("applied", 2, 2); err != nil || status != "succeeded" {
		t.Errorf("next version of an old flow = %q, %v", status, err)
	}
	if status, err := f.apply("applied", 3, 1); err == nil || !strings.Contains(err.Error(), "before its content was recorded") {
		t.Errorf("old version of an old flow = %q, %v", status, err)
	}
}
