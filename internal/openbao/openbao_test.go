package openbao

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestReadKV(t *testing.T) {
	token := "t-" + rand.Text()
	value := "v-" + rand.Text()
	var gotPath, gotToken string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotToken = r.URL.Path, r.Header.Get("X-Vault-Token")
		fmt.Fprintf(w, `{"data":{"data":{"username":"someone","token":%q,"n":3},"metadata":{"version":2}}}`, value)
	}))
	defer srv.Close()

	got, err := New(srv.URL+"/", token).ReadKV(context.Background(), DockerHubPath)
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/v1/secret/data/aiapp/dockerhub" || gotToken != token {
		t.Errorf("request path %q, token sent %v", gotPath, gotToken == token)
	}
	if len(got) != 2 || got["username"] != "someone" || got["token"] != value {
		t.Errorf("values = %d keys, username %q", len(got), got["username"])
	}
}

func TestReadKVReasons(t *testing.T) {
	for status, want := range map[int]error{
		http.StatusServiceUnavailable: ErrSealed,
		http.StatusNotFound:           ErrNotFound,
		http.StatusForbidden:          ErrDenied,
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, `{"errors":["x"]}`, status)
		}))
		_, err := New(srv.URL, "x").ReadKV(context.Background(), DockerHubPath)
		srv.Close()
		if !errors.Is(err, want) {
			t.Errorf("status %d: error %v, want %v", status, err, want)
		}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()
	if _, err := New(srv.URL, "x").ReadKV(context.Background(), DockerHubPath); err == nil {
		t.Error("no error on status 500")
	}

	srv.Close()
	if _, err := New(srv.URL, "x").ReadKV(context.Background(), DockerHubPath); err == nil {
		t.Error("no error when OpenBao does not answer")
	}
}
