// Package compose renders the docker-compose.yml that runs a model service: an
// inference engine container loading one model artifact.
//
// The file is meant for one node and is started with a single
// `docker compose up -d` in the directory it is placed in. Values that come
// from a request are written as quoted YAML scalars with "$" doubled, so an
// unusual value can neither break the YAML nor trigger compose interpolation.
package compose

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"text/template"

	"github.com/ish-hcc/ai-agent-proto/internal/model"
)

// ErrIncompatible is returned when an artifact cannot be run with a runtime.
var ErrIncompatible = errors.New("artifact is not compatible with the runtime")

// ErrInvalidOption is returned when a render option cannot be written into a
// compose file.
var ErrInvalidOption = errors.New("invalid compose option")

// envNamePattern is what an environment variable name may look like.
var envNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// hfTokenEnv is the variable vLLM reads a Hugging Face token from. Gated
// repositories need it; the value is left to the .env file beside the compose
// file so that it never appears in the rendered file itself.
const hfTokenEnv = "HF_TOKEN"

// APIKeyEnv is the variable `vllm serve` reads its API key from when no
// --api-key is given. vLLM itself asks for it on some paths only, so a file
// rendered with a key also loads the middleware of APIKeyFile, which answers
// 401 without `Authorization: Bearer <key>` on every path but /health and
// /metrics. The key goes into the environment rather than the command, so that
// it shows in neither `docker ps` nor the process list nor the arguments vLLM
// logs at start.
const APIKeyEnv = "VLLM_API_KEY"

// APIKeyFile is the file a compose file rendered with an API key mounts from
// its own folder: the middleware APIKeyMiddleware. Without the file the
// engine does not start.
const APIKeyFile = "aiapp_require_key.py"

// APIKeyMiddleware is the content of APIKeyFile.
//
//go:embed aiapp_require_key.py
var APIKeyMiddleware []byte

const (
	// apiKeyDir is where the engine container finds APIKeyFile, added to
	// PYTHONPATH.
	apiKeyDir = "/opt/aiapp/python"
	// apiKeyClass is what `vllm serve --middleware` imports.
	apiKeyClass   = "aiapp_require_key.RequireAPIKey"
	pythonPathEnv = "PYTHONPATH"
)

// pullService is the one-shot service of the ollama and docker-model-runner
// templates that pulls the model into the server.
const pullService = "model-pull"

// CompletionServices names the one-shot services of an engine's compose file
// that must exit 0 before the model service is ready. The ollama server and
// Docker Model Runner answer their health path before the model is pulled,
// so a deployment waits for the pull to finish as well. vLLM loads the model
// before /health answers and has none.
func CompletionServices(engineID string) []string {
	switch engineID {
	case model.RuntimeOllama, model.RuntimeDockerModelRunner:
		return []string{pullService}
	}
	return nil
}

// engineService is the service of every template that runs the engine.
const engineService = "engine"

// Ways a deployment checks on the node that the engine uses the GPU.
const (
	// GPUCheckNvidiaSMI looks for a compute process of the compose project
	// in `nvidia-smi --query-compute-apps`.
	GPUCheckNvidiaSMI = "nvidia-smi"
	// GPUCheckLog looks for a line of the engine service log.
	GPUCheckLog = "log"
)

// GPUCheck is how to tell on the node that an engine runs on the GPU.
type GPUCheck struct {
	// Method is GPUCheckNvidiaSMI or GPUCheckLog.
	Method string
	// Service, Pattern and Evidence are for GPUCheckLog: the compose
	// service whose log is read, the extended regular expression a line of
	// it must match, and the one that picks the lines to show when none
	// does.
	Service  string
	Pattern  string
	Evidence string
}

// GPUCheckFor gives the GPU check of an engine, or nil when it has none.
//
// vLLM holds GPU memory from the moment /health answers, so its engine
// process shows up in nvidia-smi. The ollama server holds none until a model
// is loaded, but logs at start what it will compute on; with a CUDA device it
// logs `msg="inference compute" id=0 ... library=CUDA ...`, without one
// `msg="inference compute" id=cpu library=cpu compute="" name=cpu ...`.
// Docker Model Runner starts llama-server only when a request names the
// model, and says gpuSupport=true at start for the CUDA image whether or not
// a GPU is there. Its GPU template therefore has the pull container send one
// request, after which /app/llama-server holds GPU memory and shows up in
// nvidia-smi (seen on an NVIDIA vGPU node with docker/model-runner:v1.2.11-cuda).
func GPUCheckFor(engineID string) *GPUCheck {
	switch engineID {
	case model.RuntimeVLLM, model.RuntimeDockerModelRunner:
		return &GPUCheck{Method: GPUCheckNvidiaSMI}
	case model.RuntimeOllama:
		return &GPUCheck{
			Method:   GPUCheckLog,
			Service:  engineService,
			Pattern:  `msg="inference compute".*library=(CUDA|cuda|ROCm|rocm)`,
			Evidence: `msg="inference compute"`,
		}
	}
	return nil
}

// Options are the per-deployment choices of a render.
type Options struct {
	// GPU reserves every NVIDIA GPU of the node for the engine container.
	GPU bool
	// Env is added to the engine container environment. A key that the
	// template also sets replaces the template value.
	Env map[string]string
	// Args are appended to the engine command after the arguments the
	// service sets and the artifact's catalog arguments for the runtime. Only
	// vllm takes them.
	Args []string
	// APIKey is the key a vllm engine requires, set as APIKeyEnv. The
	// rendered file then needs APIKeyFile beside it. Only vllm takes one.
	APIKey string
}

// envVar is one rendered environment entry.
type envVar struct {
	Name  string
	Value string
}

// view is what a template sees.
type view struct {
	Model    *model.Model
	Artifact *model.Artifact
	Engine   *model.RuntimeProfile
	// Image is the engine image of this render: the GPU image of the
	// profile when the GPU is asked for and the profile has one.
	Image string
	GPU   bool
	// Embedding says the model is an embedding model, which the
	// docker-model-runner GPU template loads with an embedding request.
	Embedding bool
	Args      []string
	Env       []envVar
	// KeyFile and KeyDir are APIKeyFile and apiKeyDir of a render with an
	// API key.
	KeyFile, KeyDir string
}

// Render builds the docker-compose.yml for artifact of m run with engine.
//
// It refuses the pairing unless the artifact lists the runtime and the runtime
// loads the artifact format.
func Render(m *model.Model, artifact *model.Artifact, engine *model.RuntimeProfile, opts Options) (string, error) {
	if !artifact.SupportsRuntime(engine.ID) {
		return "", fmt.Errorf("%w: artifact %s/%s does not list runtime %s", ErrIncompatible, m.ID, artifact.ID, engine.ID)
	}
	if !engine.LoadsFormat(artifact.Format) {
		return "", fmt.Errorf("%w: runtime %s does not load format %s", ErrIncompatible, engine.ID, artifact.Format)
	}

	tmpl, ok := templates[engine.ID]
	if !ok {
		return "", fmt.Errorf("%w: no compose template for runtime %s", ErrIncompatible, engine.ID)
	}

	if err := model.ValidateRuntimeArgs("args", opts.Args); err != nil {
		return "", err
	}

	v := view{Model: m, Artifact: artifact, Engine: engine, Image: engine.Image, GPU: opts.GPU}
	if opts.GPU && engine.GPUImage != "" {
		v.Image = engine.GPUImage
	}
	v.Embedding = m.HasTask("embedding")
	defaults := map[string]string{}
	switch engine.ID {
	case model.RuntimeVLLM:
		v.Args = vllmArgs(m, artifact, engine)
		v.Args = append(v.Args, artifact.RuntimeArgs(engine.ID)...)
		v.Args = append(v.Args, opts.Args...)
		defaults[hfTokenEnv] = "${" + hfTokenEnv + ":-}"
		if _, ok := opts.Env[APIKeyEnv]; ok {
			return "", fmt.Errorf("%w: env must not set %s; give the key as apiKey", ErrInvalidOption, APIKeyEnv)
		}
	default:
		if len(opts.Args) > 0 {
			return "", fmt.Errorf("%w: args are not supported by runtime %s", ErrInvalidOption, engine.ID)
		}
		if opts.APIKey != "" {
			return "", fmt.Errorf("%w: apiKey is not supported by runtime %s, which has no API key", ErrInvalidOption, engine.ID)
		}
	}
	env, err := mergeEnv(defaults, opts.Env)
	if err != nil {
		return "", err
	}
	if opts.APIKey != "" {
		// vLLM puts the middleware of the last --middleware outermost.
		v.Args = append(v.Args, "--middleware", apiKeyClass)
		v.KeyFile, v.KeyDir = APIKeyFile, apiKeyDir
		path := apiKeyDir
		if given := opts.Env[pythonPathEnv]; given != "" {
			path += ":" + given
		}
		env = slices.DeleteFunc(env, func(e envVar) bool { return e.Name == pythonPathEnv })
		env = append(env, envVar{Name: APIKeyEnv, Value: escapeDollar(opts.APIKey)}, envVar{Name: pythonPathEnv, Value: escapeDollar(path)})
		sort.Slice(env, func(i, j int) bool { return env[i].Name < env[j].Name })
	}
	v.Env = env

	var out bytes.Buffer
	if err := tmpl.Execute(&out, v); err != nil {
		return "", fmt.Errorf("failed to render compose file: %w", err)
	}
	return out.String(), nil
}

// vllmArgs are the arguments after the image entrypoint, `vllm serve`.
//
// An embedding model is started with --runner pooling. vLLM picks the runner
// from the architecture by default, and an embedding model built on a causal
// language model architecture (Qwen3-Embedding is Qwen3ForCausalLM) would
// otherwise come up as a text generator.
func vllmArgs(m *model.Model, artifact *model.Artifact, engine *model.RuntimeProfile) []string {
	args := []string{"--model", artifact.Ref, "--port", fmt.Sprint(engine.Port)}
	if m.HasTask("embedding") {
		args = append(args, "--runner", "pooling")
	}
	return args
}

// mergeEnv lays extra over defaults and orders the result by name, so the same
// request always renders the same file.
func mergeEnv(defaults, extra map[string]string) ([]envVar, error) {
	merged := make(map[string]string, len(defaults)+len(extra))
	for name, value := range defaults {
		merged[name] = value
	}
	for name, value := range extra {
		if !envNamePattern.MatchString(name) {
			return nil, fmt.Errorf("%w: environment variable name %q must match [A-Za-z_][A-Za-z0-9_]*", ErrInvalidOption, name)
		}
		merged[name] = escapeDollar(value)
	}
	out := make([]envVar, 0, len(merged))
	for name, value := range merged {
		out = append(out, envVar{Name: name, Value: value})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// escapeDollar keeps compose from interpolating a literal value.
func escapeDollar(value string) string {
	return strings.ReplaceAll(value, "$", "$$")
}

// quote writes s as a double quoted YAML scalar. JSON string syntax is a
// subset of YAML double quoted syntax.
func quote(s string) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	return strings.TrimSuffix(buf.String(), "\n")
}

// quoteLiteral quotes a value that compose must not interpolate.
func quoteLiteral(s string) string {
	return quote(escapeDollar(s))
}

var funcs = template.FuncMap{
	"q":  quote,
	"ql": quoteLiteral,
}

// gpuBlock reserves every NVIDIA GPU of the node. The node needs the NVIDIA
// driver and nvidia-container-toolkit.
const gpuBlock = `{{define "gpu"}}{{if .GPU}}
    deploy:
      resources:
        reservations:
          devices:
            - driver: nvidia
              count: all
              capabilities: [gpu]{{end}}{{end}}`

const envBlock = `{{define "env"}}{{if .Env}}
    environment:{{range .Env}}
      {{q .Name}}: {{q .Value}}{{end}}{{end}}{{end}}`

// vllmTemplate runs the OpenAI compatible vLLM server. The Hugging Face cache
// is a named volume, so a restart does not download the weights again. vLLM
// shares tensors between processes through shared memory, which the default
// container /dev/shm is too small for, hence ipc: host.
const vllmTemplate = `# Model service: {{.Model.ID}} ({{.Artifact.ID}}) on {{.Engine.ID}}.
# Generated by the AI-App service. HF_TOKEN is read from the environment or
# from a .env file next to this file.
services:
  engine:
    image: {{ql .Image}}
    restart: unless-stopped
    command: [{{range $i, $a := .Args}}{{if $i}}, {{end}}{{ql $a}}{{end}}]
    ports:
      - "{{.Engine.Port}}:{{.Engine.Port}}"
    ipc: host{{template "env" .}}
    volumes:
      - hf-cache:/root/.cache/huggingface{{if .KeyFile}}
      - ./{{.KeyFile}}:{{.KeyDir}}/{{.KeyFile}}:ro{{end}}{{template "gpu" .}}

volumes:
  hf-cache:
`

// ollamaTemplate runs the Ollama server and, once it answers, a one-shot
// container that pulls the model into the server and exits. Both start from
// one `docker compose up -d`; the pull container is not restarted, and pulling
// a model that is already there finishes at once.
const ollamaTemplate = `# Model service: {{.Model.ID}} ({{.Artifact.ID}}) on {{.Engine.ID}}.
# Generated by the AI-App service. The model-pull container exits after the
# model is pulled; that is expected.
services:
  engine:
    image: {{ql .Image}}
    restart: unless-stopped
    ports:
      - "{{.Engine.Port}}:{{.Engine.Port}}"{{template "env" .}}
    volumes:
      - ollama:/root/.ollama
    healthcheck:
      test: ["CMD", "ollama", "list"]
      interval: 5s
      timeout: 5s
      retries: 60{{template "gpu" .}}

  model-pull:
    image: {{ql .Image}}
    restart: "no"
    depends_on:
      engine:
        condition: service_healthy
    environment:
      OLLAMA_HOST: "http://engine:{{.Engine.Port}}"
    command: ["pull", {{ql .Artifact.Ref}}]

volumes:
  ollama:
`

// dmrTemplate runs Docker Model Runner from its image, without the docker
// model CLI plugin, and, once it answers, a one-shot container that asks it
// to pull the model and exits. The image has curl and no CLI, so the pull is
// the POST /models/create the CLI itself sends. The runner streams one JSON
// object per line and answers 200 even when the pull fails, so the container
// exits 0 only when the last line reports success. The model reference
// reaches the script through the environment, not through the script text.
// Pulling a model that is already in the volume finishes at once. With the GPU
// asked for, every service runs the CUDA image, so the node pulls one image,
// and only the engine reserves the GPU. The runner loads a model at the first
// request that names it, so the GPU pull container then sends one: the GPU
// check that follows needs the model on the GPU. It is an embedding request
// for an embedding model and a chat completion otherwise, with the other as
// the fallback, because a chat completion also loads an embedding model, in
// a second llama-server that holds GPU memory for nothing.
//
// The runner does not run as root, and its user has another uid in the CUDA
// image than in the CPU image, while the models volume outlives a deployment.
// A one-shot container therefore runs first, as root, and gives the volume to
// the runner user of the image being deployed, by name; without it a node
// that changes between the two images could read its models but pull none.
// It does so at every deployment, without looking at the owner first: the
// chown of these images changes the top folder before what is in it, so a
// run that was cut short leaves a top folder that looks done.
const dmrTemplate = `# Model service: {{.Model.ID}} ({{.Artifact.ID}}) on {{.Engine.ID}}.
# Generated by the AI-App service. The model-pull container exits after the
# model is pulled, and the models-owner container before the engine starts;
# that is expected.
services:
  models-owner:
    image: {{ql .Image}}
    restart: "no"
    user: "0:0"
    entrypoint: ["/bin/sh", "-c"]
    command:
      - |
        chown -R modelrunner:modelrunner /models
    volumes:
      - models:/models

  engine:
    image: {{ql .Image}}
    restart: unless-stopped
    depends_on:
      models-owner:
        condition: service_completed_successfully
    ports:
      - "{{.Engine.Port}}:{{.Engine.Port}}"{{template "env" .}}
    volumes:
      - models:/models
    healthcheck:
      test: ["CMD", "curl", "-fsS", "-o", "/dev/null", "http://127.0.0.1:{{.Engine.Port}}/"]
      interval: 5s
      timeout: 5s
      retries: 60{{template "gpu" .}}

  model-pull:
    image: {{ql .Image}}
    restart: "no"
    depends_on:
      engine:
        condition: service_healthy
    environment:
      "MODEL_REF": {{ql .Artifact.Ref}}
    entrypoint: ["/bin/sh", "-c"]
    command:
      - |
        out=$$(curl -sS -H 'Accept: application/json' -H 'Content-Type: application/json' -d "{\"from\":\"$$MODEL_REF\"}" http://engine:{{.Engine.Port}}/models/create) || exit 1
        echo "$$out" | tail -n 1
        echo "$$out" | tail -n 1 | grep -q '"type":"success"'{{if .GPU}} || exit 1
        api=http://engine:{{.Engine.Port}}{{.Engine.APIBasePath}}
        chat() { curl -fsS -o /dev/null -H 'Content-Type: application/json' -d "{\"model\":\"$$MODEL_REF\",\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}],\"max_tokens\":1}" $$api/chat/completions; }
        embed() { curl -fsS -o /dev/null -H 'Content-Type: application/json' -d "{\"model\":\"$$MODEL_REF\",\"input\":\"hi\"}" $$api/embeddings; }
        {{if .Embedding}}embed 2>/dev/null || chat{{else}}chat 2>/dev/null || embed{{end}} && exit 0
        echo "the model was pulled but did not load: neither a chat completion nor an embedding request succeeded"
        exit 1{{end}}

volumes:
  models:
`

var templates = func() map[string]*template.Template {
	parse := func(name, text string) *template.Template {
		t := template.Must(template.New(name).Funcs(funcs).Parse(text))
		template.Must(t.Parse(gpuBlock))
		template.Must(t.Parse(envBlock))
		return t
	}
	return map[string]*template.Template{
		model.RuntimeVLLM:              parse(model.RuntimeVLLM, vllmTemplate),
		model.RuntimeOllama:            parse(model.RuntimeOllama, ollamaTemplate),
		model.RuntimeDockerModelRunner: parse(model.RuntimeDockerModelRunner, dmrTemplate),
	}
}()
