package sources

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ish-hcc/ai-agent-proto/internal/catalogsync"
	"github.com/ish-hcc/ai-agent-proto/internal/model"
)

func dmrRoute(r *http.Request) (string, int) {
	p := r.URL.Path
	if p == "/v2/namespaces/ai/repositories" {
		if r.URL.Query().Get("page") != "1" {
			return "", http.StatusForbidden
		}
		return "dmr_repos.json", 0
	}
	if name, ok := strings.CutPrefix(p, "/v2/namespaces/ai/repositories/"); ok {
		return "dmr_tags_" + strings.TrimSuffix(name, "/tags") + ".json", 0
	}
	return "", 0
}

func TestDockerModelRunnerFetch(t *testing.T) {
	fs := newFixtureServer(t, dmrRoute)
	models, err := (&DockerModelRunner{HubURL: fs.URL}).Fetch(context.Background(), opts(fs, 10))
	if err != nil {
		t.Fatal(err)
	}
	mustValid(t, model.OriginDockerModelRunner, models)
	if len(models) != 3 {
		t.Fatalf("got %d models, want 3", len(models))
	}
	got := byID(models)

	smol, ok := got["dmr-smollm2"]
	if !ok || smol.ID != catalogsync.ModelID("dmr", "smollm2") || smol.Name != "smollm2" || len(smol.Tasks) != 0 {
		t.Fatalf("smollm2 = %+v", smol)
	}
	type art struct{ id, ref, format, precision string }
	var arts []art
	for _, a := range smol.Artifacts {
		arts = append(arts, art{a.ID, a.Ref, a.Format, a.Precision})
		if a.Source != "docker-model-runner" || a.SizeGiB <= 0 {
			t.Errorf("artifact %+v", a)
		}
		// Only a GGUF tag runs on the docker-model-runner profile.
		if runs := a.SupportsRuntime(model.RuntimeDockerModelRunner); runs != (a.Format == "gguf") || len(a.Runtimes) > 1 {
			t.Errorf("artifact %s (%s) runtimes = %+v", a.ID, a.Format, a.Runtimes)
		}
	}
	// "latest" and "360m" name no format and are skipped. 360M-Q4_K_M and
	// 360m-q4_K_M fold to the same ID, so the second gets a hash tail.
	want := []art{
		{"360m-safetensors", "ai/smollm2:360m-safetensors", "safetensors", ""},
		{"360m-q4_k_m", "ai/smollm2:360m-q4_K_M", "gguf", "q4_K_M"},
		{"360m-mlx", "ai/smollm2:360m-mlx", "mlx", ""},
		{"360m-f16", "ai/smollm2:360m-f16", "gguf", "f16"},
	}
	if len(arts) != 5 || !slices.Equal(arts[:4], want) {
		t.Fatalf("artifacts = %+v", arts)
	}
	if last := arts[4]; !strings.HasPrefix(last.id, "360m-q4_k_m-") || last.ref != "ai/smollm2:360M-Q4_K_M" || last.precision != "Q4_K_M" {
		t.Errorf("folded tag = %+v", last)
	}

	mx := got["dmr-mxbai-embed-large"]
	if len(mx.Artifacts) != 1 || mx.Artifacts[0].Format != "gguf" || mx.Artifacts[0].Precision != "F16" ||
		!slices.Equal(mx.Tasks, []string{"embedding"}) {
		t.Errorf("mxbai = %+v", mx)
	}
	q := got["dmr-qwen3-vllm"]
	if len(q.Artifacts) != 4 {
		t.Errorf("qwen3-vllm artifacts = %+v", q.Artifacts)
	}
	for _, a := range q.Artifacts {
		if a.Format != "safetensors" {
			t.Errorf("qwen3-vllm %s format %s", a.ID, a.Format)
		}
	}

	// The repository description is copied; smollm2 states none.
	if smol.Description != "" || mx.Description != "mxbai-embed-large-v1 is a top English embed model by Mixedbread AI, great for RAG and more." {
		t.Errorf("descriptions %q, %q", smol.Description, mx.Description)
	}

	if reqs := fs.requests(); reqs[0].URL.Query().Get("page_size") != "10" {
		t.Errorf("first request %s", reqs[0].URL)
	}
}

func TestDockerModelRunnerLimitAndPaging(t *testing.T) {
	// Two repositories a page; the third page is refused as Docker Hub
	// refuses anonymous paging past 100 entries.
	var mu sync.Mutex
	var pages []string
	seenPages := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(pages)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/namespaces/ai/repositories" {
			page := r.URL.Query().Get("page")
			mu.Lock()
			pages = append(pages, page)
			mu.Unlock()
			switch page {
			case "1":
				fmt.Fprint(w, `{"next":"x","results":[{"name":"a"},{"name":"b"}]}`)
			case "2":
				fmt.Fprint(w, `{"next":"x","results":[{"name":"c"},{"name":"broken"}]}`)
			default:
				http.Error(w, `{"message":"pagination offset too large"}`, http.StatusForbidden)
			}
			return
		}
		if strings.Contains(r.URL.Path, "/broken/") {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		fmt.Fprint(w, `{"results":[{"name":"1B-Q4_K_M","full_size":1073741824}]}`)
	}))
	defer srv.Close()
	src := &DockerModelRunner{HubURL: srv.URL}

	models, err := src.Fetch(context.Background(), catalogsync.Options{Limit: 3, Client: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 3 || !slices.Equal(seenPages(), []string{"1", "2"}) {
		t.Errorf("limit 3: %d models, pages %v", len(models), seenPages())
	}

	mu.Lock()
	pages = nil
	mu.Unlock()
	models, err = src.Fetch(context.Background(), catalogsync.Options{Limit: 10, Client: srv.Client()})
	if inc := incompleteOf(t, err); !slices.Equal(inc.Gaps.Unread, []string{"dmr-broken"}) || inc.Gaps.Truncated {
		t.Errorf("incomplete = %+v, want dmr-broken unread and the refused page 3 taken for the end", inc)
	}
	mustValid(t, model.OriginDockerModelRunner, models)
	// a, b, c; broken's tags fail and it is left out; page 3 is refused.
	if len(models) != 3 || !slices.Equal(seenPages(), []string{"1", "2", "3"}) {
		t.Errorf("limit 10: %d models, pages %v", len(models), seenPages())
	}
}

// Logged in, Docker Hub gives every page, so a page that fails is not the
// end of the listing: the fetch fails rather than return the part it read,
// which the catalog would take for the whole and mark the rest stale.
func TestDockerModelRunnerLoggedInFailsWhenALaterPageFails(t *testing.T) {
	username, secret, bearer := "someone", "s-"+rand.Text(), "b-"+rand.Text()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v2/auth/token":
			fmt.Fprintf(w, `{"access_token":%q}`, bearer)
		case r.URL.Path == "/v2/namespaces/ai/repositories" && r.URL.Query().Get("page") == "1":
			fmt.Fprint(w, `{"next":"x","results":[{"name":"a"},{"name":"b"}]}`)
		case r.URL.Path == "/v2/namespaces/ai/repositories":
			http.Error(w, "boom", http.StatusBadGateway)
		default:
			fmt.Fprint(w, `{"results":[{"name":"1B-Q4_K_M","full_size":1073741824}]}`)
		}
	}))
	defer srv.Close()
	opt := catalogsync.Options{Limit: 10, Client: srv.Client()}

	loggedIn := &DockerModelRunner{HubURL: srv.URL, Credentials: func(context.Context) (string, string, error) {
		return username, secret, nil
	}}
	models, err := loggedIn.Fetch(context.Background(), opt)
	if err == nil || !strings.Contains(err.Error(), "page 2") {
		t.Errorf("logged in, page 2 failing: %d models, err %v; want an error that names page 2", len(models), err)
	}
	if len(models) != 0 {
		t.Errorf("logged in, page 2 failing: %d models returned with the error, want none", len(models))
	}

	// Anonymous, page 1 is all there would be anyway: it is returned, and
	// the listing is not taken for whole.
	models, err = (&DockerModelRunner{HubURL: srv.URL}).Fetch(context.Background(), opt)
	if inc := incompleteOf(t, err); !inc.Gaps.Truncated || !strings.Contains(inc.Reason, "page 2") || len(models) != 2 {
		t.Errorf("anonymous, page 2 failing: %d models, incomplete %+v; want the 2 of page 1, truncated", len(models), inc)
	}
}

func TestDockerModelRunnerListingError(t *testing.T) {
	fs := newFixtureServer(t, func(r *http.Request) (string, int) { return "", http.StatusForbidden })
	if _, err := (&DockerModelRunner{HubURL: fs.URL}).Fetch(context.Background(), opts(fs, 3)); err == nil {
		t.Error("no error when the first page fails")
	}
}

func TestDMRTagFormat(t *testing.T) {
	for _, c := range []struct{ repo, tag, format, precision string }{
		{"gemma4", "e4b-q4_K_M", "gguf", "q4_K_M"},
		{"gemma4", "e4b-bf16", "gguf", "bf16"},
		{"gemma4", "31b-mlx-4bit", "mlx", "4bit"},
		{"gemma4", "12b-safetensors", "safetensors", ""},
		{"gemma4", "e4b-mtp", "", ""},
		{"gemma4", "latest", "", ""},
		{"stable-diffusion", "Q4", "gguf", "Q4"},
		{"gpt-oss", "20B-MXFP4", "gguf", "MXFP4"},
		{"qwen3-vllm", "8B", "safetensors", ""},
		{"gemma4-safetensors", "latest", "safetensors", ""},
		{"qwen3-vllm", "8B-FP8", "safetensors", ""},
	} {
		f, p := dmrTagFormat(c.repo, c.tag)
		if f != c.format || p != c.precision {
			t.Errorf("%s:%s = %q %q, want %q %q", c.repo, c.tag, f, p, c.format, c.precision)
		}
	}
}

// hubWithLogin stands in for Docker Hub: it gives a bearer token to one
// account and, like Docker Hub, lists the second page of repositories only
// to a caller that sends it. It returns how many logins it saw.
func hubWithLogin(t *testing.T, username, secret, bearer string) (*httptest.Server, func() int) {
	t.Helper()
	var mu sync.Mutex
	logins := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authed := r.Header.Get("Authorization") == "Bearer "+bearer
		switch {
		case r.URL.Path == "/v2/auth/token":
			mu.Lock()
			logins++
			mu.Unlock()
			var in struct{ Identifier, Secret string }
			if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&in) != nil ||
				in.Identifier != username || in.Secret != secret {
				http.Error(w, `{"message":"unauthorized"}`, http.StatusUnauthorized)
				return
			}
			fmt.Fprintf(w, `{"access_token":%q}`, bearer)
		case r.URL.Path == "/v2/namespaces/ai/repositories":
			switch r.URL.Query().Get("page") {
			case "1":
				fmt.Fprint(w, `{"next":"x","results":[{"name":"a"},{"name":"b"}]}`)
			case "2":
				if !authed {
					http.Error(w, `{"message":"pagination offset too large for anonymous requests"}`, http.StatusForbidden)
					return
				}
				fmt.Fprint(w, `{"next":"","results":[{"name":"c"}]}`)
			}
		case strings.Contains(r.URL.Path, "/c/") && !authed:
			http.Error(w, "the tags of c were asked for without the token", http.StatusUnauthorized)
		default:
			fmt.Fprint(w, `{"results":[{"name":"1B-Q4_K_M","full_size":1073741824}]}`)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, func() int {
		mu.Lock()
		defer mu.Unlock()
		return logins
	}
}

func TestDockerModelRunnerLogsInToListPastTheAnonymousLimit(t *testing.T) {
	username, secret, bearer := "someone", "s-"+rand.Text(), "b-"+rand.Text()
	srv, logins := hubWithLogin(t, username, secret, bearer)
	opt := catalogsync.Options{Limit: 2, Client: srv.Client()}
	fetch := func(creds DockerHubCredentials) int {
		t.Helper()
		models, err := (&DockerModelRunner{HubURL: srv.URL, Credentials: creds}).Fetch(context.Background(), opt)
		if err != nil {
			t.Fatal(err)
		}
		return len(models)
	}
	none := func(context.Context) (string, string, error) {
		return "", "", fmt.Errorf("%w (register one)", ErrNoDockerHubAccount)
	}

	if got := fetch(nil); got != 2 || logins() != 0 {
		t.Errorf("no credentials: %d models, %d logins; want 2 and no login", got, logins())
	}
	if got := fetch(func(context.Context) (string, string, error) { return username, secret, nil }); got != 3 || logins() != 1 {
		t.Errorf("accepted credentials: %d models, %d logins; want all 3 past the limit of 2, tags read with the token too", got, logins())
	}
	if got := fetch(none); got != 2 {
		t.Errorf("no account registered: %d models, want the 2 of the anonymous listing", got)
	}
	// Every way of having an account that cannot be used ends in the
	// anonymous listing rather than in a failed fetch, and is told.
	for name, creds := range map[string]DockerHubCredentials{
		"unreadable":       func(context.Context) (string, string, error) { return "", "", errors.New("sealed") },
		"refused by Hub":   func(context.Context) (string, string, error) { return username, "wrong", nil },
		"without a token":  func(context.Context) (string, string, error) { return username, "", nil },
		"without the name": func(context.Context) (string, string, error) { return "", secret, nil },
	} {
		models, err := (&DockerModelRunner{HubURL: srv.URL, Credentials: creds}).Fetch(context.Background(), opt)
		if inc := incompleteOf(t, err); !inc.Gaps.Truncated || len(models) != 2 {
			t.Errorf("credentials %s: %d models, incomplete %+v; want the 2 of the anonymous listing, truncated", name, len(models), inc)
		}
	}
}

func TestNewGivesTheCredentialsToDockerModelRunnerOnly(t *testing.T) {
	creds := func(context.Context) (string, string, error) { return "", "", nil }
	srcs, err := New(Names(), WithDockerHubCredentials(creds))
	if err != nil {
		t.Fatal(err)
	}
	for _, src := range srcs {
		if dmr, ok := src.(*DockerModelRunner); ok && dmr.Credentials == nil {
			t.Error("the docker-model-runner source was not given the credentials")
		}
	}
	srcs, err = New([]string{model.OriginDockerModelRunner})
	if err != nil || srcs[0].(*DockerModelRunner).Credentials != nil {
		t.Errorf("without the option: credentials set or error %v", err)
	}
}
