package sources

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ish-hcc/ai-agent-proto/internal/catalogsync"
	"github.com/ish-hcc/ai-agent-proto/internal/modelcat"
)

// faultyServer answers like handler, but with status for every request whose
// path and query contain a string set to that status.
type faultyServer struct {
	*httptest.Server
	mu     sync.Mutex
	faults map[string]int
}

func newFaultyServer(t *testing.T, handler http.HandlerFunc) *faultyServer {
	t.Helper()
	fs := &faultyServer{}
	fs.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fs.mu.Lock()
		defer fs.mu.Unlock()
		for part, status := range fs.faults {
			if strings.Contains(r.URL.String(), part) {
				http.Error(w, "fault", status)
				return
			}
		}
		handler(w, r)
	}))
	t.Cleanup(fs.Close)
	return fs
}

func (fs *faultyServer) fail(faults map[string]int) {
	fs.mu.Lock()
	fs.faults = faults
	fs.mu.Unlock()
}

// incompleteOf returns the *catalogsync.Incomplete err is.
func incompleteOf(t *testing.T, err error) *catalogsync.Incomplete {
	t.Helper()
	var inc *catalogsync.Incomplete
	if !errors.As(err, &inc) {
		t.Fatalf("err = %v, want an incomplete fetch", err)
	}
	return inc
}

// syncOnce runs src against store once and returns its result.
func syncOnce(t *testing.T, store *modelcat.Store, src catalogsync.Source, client *http.Client, limit int) catalogsync.SourceResult {
	t.Helper()
	r := catalogsync.NewRunner(store, []catalogsync.Source{src}, catalogsync.Options{Limit: limit, Client: client}, time.Hour)
	r.SetChecker(func(context.Context, catalogsync.Source, catalogsync.Options) error { return nil })
	if err := r.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	return r.Status().Sources[0]
}

// staleIDs names the entries of store marked stale.
func staleIDs(store *modelcat.Store) string {
	var ids []string
	for _, m := range store.List(context.Background(), modelcat.Filter{}) {
		if m.Stale {
			ids = append(ids, m.ID)
		}
	}
	return strings.Join(ids, ",")
}

// hub stands in for Docker Hub with the repositories a, b and c, c on a
// second page that an anonymous caller is refused.
func hub(w http.ResponseWriter, r *http.Request) {
	authed := r.Header.Get("Authorization") != ""
	switch {
	case r.URL.Path == "/v2/auth/token":
		_, _ = fmt.Fprint(w, `{"access_token":"bearer"}`)
	case strings.HasSuffix(r.URL.Path, "/tags"):
		_, _ = fmt.Fprint(w, `{"results":[{"name":"1B-Q4_K_M","full_size":1073741824}]}`)
	case r.URL.Query().Get("page") == "1":
		_, _ = fmt.Fprint(w, `{"next":"x","results":[{"name":"a"},{"name":"b"}]}`)
	case authed:
		_, _ = fmt.Fprint(w, `{"next":"","results":[{"name":"c"}]}`)
	default:
		http.Error(w, "pagination offset too large for anonymous requests", http.StatusForbidden)
	}
}

func TestDockerModelRunnerFailuresStaleNothingTheyHid(t *testing.T) {
	account := func(context.Context) (string, string, error) { return "someone", "token", nil }
	for name, tc := range map[string]struct {
		creds  DockerHubCredentials
		faults map[string]int
		stale  string
		reason string
	}{
		"OpenBao does not answer": {
			creds:  func(context.Context) (string, string, error) { return "", "", errors.New("no answer from 192.0.2.1") },
			reason: "account could not be read",
		},
		"login answers 503":   {creds: account, faults: map[string]int{"/v2/auth/token": 503}, reason: "503"},
		"login answers 401":   {creds: account, faults: map[string]int{"/v2/auth/token": 401}, reason: "401"},
		"tags answer 429":     {creds: account, faults: map[string]int{"/b/tags": 429}, reason: "1 of 3"},
		"tags are gone (404)": {creds: account, faults: map[string]int{"/b/tags": 404}, stale: "dmr-b"},
	} {
		t.Run(name, func(t *testing.T) {
			fs := newFaultyServer(t, hub)
			store, _, _ := modelcat.Open("")
			if got := syncOnce(t, store, &DockerModelRunner{HubURL: fs.URL, Credentials: account}, fs.Client(), 100); got.Fetched != 3 {
				t.Fatalf("first run = %+v, want 3 models", got)
			}
			fs.fail(tc.faults)
			got := syncOnce(t, store, &DockerModelRunner{HubURL: fs.URL, Credentials: tc.creds}, fs.Client(), 100)
			if s := staleIDs(store); s != tc.stale {
				t.Errorf("stale = %q, want %q (result %+v)", s, tc.stale, got)
			}
			if got.Error != "" || (tc.reason == "") != (got.Incomplete == "") || !strings.Contains(got.Incomplete, tc.reason) {
				t.Errorf("error %q, incomplete %q; want no error and a reason with %q", got.Error, got.Incomplete, tc.reason)
			}
			if strings.Contains(got.Incomplete, "192.0.2.1") {
				t.Errorf("incomplete %q names the address of OpenBao", got.Incomplete)
			}
			kept := 0
			if tc.reason != "" {
				kept = 1
			}
			if got.Counts.Kept != kept {
				t.Errorf("kept = %d, want %d", got.Counts.Kept, kept)
			}
		})
	}
}

func TestOllamaFailuresStaleNothingTheyHid(t *testing.T) {
	route := ollamaRoute()
	page := ""
	fs := newFaultyServer(t, func(w http.ResponseWriter, r *http.Request) {
		if page != "" && r.URL.Path == "/library" {
			_, _ = fmt.Fprint(w, page)
			return
		}
		file, _ := route(r)
		if file == "" {
			http.NotFound(w, r)
			return
		}
		http.ServeFile(w, r, "testdata/"+file)
	})
	store, _, _ := modelcat.Open("")
	src := &Ollama{LibraryURL: fs.URL, RegistryURL: fs.URL}
	if got := syncOnce(t, store, src, fs.Client(), 100); got.Fetched != 3 {
		t.Fatalf("first run = %+v, want 3 models", got)
	}

	fs.fail(map[string]int{"/nomic-embed-text/manifests/": 503, "/qwen3/manifests/8b": 503})
	got := syncOnce(t, store, src, fs.Client(), 100)
	if s := staleIDs(store); s != "" {
		t.Errorf("registry 503: stale = %q, want none (result %+v)", s, got)
	}
	if got.Counts.Kept != 2 || !strings.Contains(got.Incomplete, "2 of 4 models") || !strings.Contains(got.Incomplete, "503") {
		t.Errorf("registry 503: kept %d, incomplete %q; want 2 kept and the reason with its count", got.Counts.Kept, got.Incomplete)
	}
	if m, _ := store.Get(context.Background(), "ollama-qwen3"); len(m.Artifacts) != 2 {
		t.Errorf("registry 503 for one tag: qwen3 has %d artifacts, want both kept", len(m.Artifacts))
	}

	fs.fail(nil)
	fs.mu.Lock()
	page = "<html>a new layout</html>"
	fs.mu.Unlock()
	got = syncOnce(t, store, src, fs.Client(), 100)
	if s := staleIDs(store); s != "" || got.Error == "" {
		t.Errorf("page with no model: stale = %q, error %q; want none stale and an error", s, got.Error)
	}
}

func TestHuggingFaceKeepsAKnownSizeWhenItsFileListFails(t *testing.T) {
	size := "1073741824"
	fs := newFaultyServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/models" {
			_, _ = fmt.Fprint(w, `[{"id":"acme/sized","safetensors":{"parameters":{"BF16":5},"total":5}}]`)
			return
		}
		_, _ = fmt.Fprintf(w, `{"siblings":[{"rfilename":"model.safetensors","size":%s}]}`, size)
	})
	store, _, _ := modelcat.Open("")
	src := &HuggingFace{BaseURL: fs.URL}
	sizeNow := func() float64 {
		m, err := store.Get(context.Background(), "hf-acme--sized")
		if err != nil {
			t.Fatal(err)
		}
		return m.Artifacts[0].SizeGiB
	}
	syncOnce(t, store, src, fs.Client(), 10)
	if got := sizeNow(); got != 1 {
		t.Fatalf("size = %v GiB, want 1", got)
	}

	fs.fail(map[string]int{"blobs=true": 503})
	got := syncOnce(t, store, src, fs.Client(), 10)
	if s := sizeNow(); s != 1 || got.Counts.Updated != 1 {
		t.Errorf("file list 503: size = %v GiB, result %+v; want the known size kept and the rest updated", s, got)
	}

	// A file list that is read and holds nothing does change the size.
	fs.fail(nil)
	size = "0"
	syncOnce(t, store, src, fs.Client(), 10)
	if got := sizeNow(); got != 0 {
		t.Errorf("file list with nothing in it: size = %v GiB, want 0", got)
	}
}
