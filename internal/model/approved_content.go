package model

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// ApprovedContent is what stands behind the names of an approved deployment
// request, as it was when the request was approved. The catalog entry of a
// model and the files of an application version can be replaced under the same
// name; a deployment whose content is no longer this one is refused.
type ApprovedContent struct {
	// Inference is set when the request deploys an inference service.
	Inference *ApprovedInference `json:"inference,omitempty"`
	// App is set when the request deploys an application.
	App *ApprovedApp `json:"app,omitempty"`
}

// ApprovedInference is every part of the model catalog and the runtime profile
// that ends up in the compose file of an inference service.
type ApprovedInference struct {
	Source string `json:"source" example:"huggingface"`
	Ref    string `json:"ref" example:"Qwen/Qwen3-VL-8B-Instruct"`
	Format string `json:"format" example:"hf"`
	// RuntimeArgs are the arguments the catalog gives the artifact on the
	// runtime.
	RuntimeArgs []string `json:"runtimeArgs,omitempty" example:"--max-model-len,32768"`
	// Embedding is true for a model served as an embedding model.
	Embedding bool `json:"embedding,omitempty" example:"false"`
	// Image and GPUImage are the container images of the runtime.
	Image    string `json:"image" example:"vllm/vllm-openai:v0.32.0"`
	GPUImage string `json:"gpuImage,omitempty"`
}

// ApprovedApp is the content of an application version.
type ApprovedApp struct {
	// SHA256 covers the script, the name and content of every file, and the
	// ports; see AppContentDigest.
	SHA256 string `json:"sha256" example:"9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"`
}

// ApprovedInferenceContent collects the content of artifact of m on runtime.
func ApprovedInferenceContent(m *Model, artifact *Artifact, runtime *RuntimeProfile) *ApprovedContent {
	return &ApprovedContent{Inference: &ApprovedInference{
		Source: artifact.Source, Ref: artifact.Ref, Format: artifact.Format,
		RuntimeArgs: slices.Clone(artifact.RuntimeArgs(runtime.ID)), Embedding: m.HasTask("embedding"),
		Image: runtime.Image, GPUImage: runtime.GPUImage,
	}}
}

// ApprovedAppContent collects the content of an application version from its
// script, the digests of its files and its ports.
func ApprovedAppContent(script string, files []AppFile, ports []int) *ApprovedContent {
	return &ApprovedContent{App: &ApprovedApp{SHA256: AppContentDigest(script, files, ports)}}
}

// AppContentDigest is the hex encoded SHA-256 over the script, the name and
// SHA-256 of every file, in name order, and the ports.
func AppContentDigest(script string, files []AppFile, ports []int) string {
	type file struct{ Name, SHA256 string }
	content := struct {
		Script string
		Files  []file
		Ports  []int
	}{Script: script, Files: make([]file, 0, len(files)), Ports: append([]int{}, ports...)}
	for _, f := range files {
		content.Files = append(content.Files, file{Name: f.Name, SHA256: strings.ToLower(f.SHA256)})
	}
	slices.SortFunc(content.Files, func(a, b file) int { return strings.Compare(a.Name, b.Name) })
	// Strings and numbers always encode.
	encoded, _ := json.Marshal(content)
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

// Changed says in which way now differs from the approved content c, or ""
// when it does not.
func (c *ApprovedContent) Changed(now *ApprovedContent) string {
	if c == nil || now == nil || (c.Inference == nil) != (now.Inference == nil) || (c.App == nil) != (now.App == nil) ||
		(c.Inference == nil && c.App == nil) {
		return "its content is not known"
	}
	if c.App != nil && c.App.SHA256 != now.App.SHA256 {
		return fmt.Sprintf("the files, script or ports of the application changed (SHA-256 %s, approved %s)", now.App.SHA256, c.App.SHA256)
	}
	if c.Inference == nil {
		return ""
	}
	a, b := c.Inference, now.Inference
	for _, field := range []struct{ name, approved, now string }{
		{"source", a.Source, b.Source},
		{"ref", a.Ref, b.Ref},
		{"format", a.Format, b.Format},
		{"runtime arguments", strings.Join(a.RuntimeArgs, " "), strings.Join(b.RuntimeArgs, " ")},
		{"embedding task", fmt.Sprint(a.Embedding), fmt.Sprint(b.Embedding)},
		{"runtime image", a.Image, b.Image},
		{"runtime GPU image", a.GPUImage, b.GPUImage},
	} {
		if field.approved != field.now {
			return fmt.Sprintf("the %s of the model changed to %q, approved %q", field.name, field.now, field.approved)
		}
	}
	if !slices.Equal(a.RuntimeArgs, b.RuntimeArgs) {
		return "the runtime arguments of the model changed"
	}
	return ""
}
