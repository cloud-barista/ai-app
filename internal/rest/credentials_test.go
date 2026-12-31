package rest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ish-hcc/ai-agent-proto/internal/config"
	"github.com/ish-hcc/ai-agent-proto/internal/model"
	"github.com/ish-hcc/ai-agent-proto/internal/modelcat"
	"github.com/ish-hcc/ai-agent-proto/internal/openbao"
	"github.com/ish-hcc/ai-agent-proto/internal/tools"
)

// memSecrets is a SecretStore kept in memory. A set err fails every call, a
// set readErr every read.
type memSecrets struct {
	values  map[string]map[string]string
	err     error
	readErr error
}

func (m *memSecrets) ReadKV(_ context.Context, path string) (openbao.Secret, error) {
	if m.err != nil {
		return openbao.Secret{}, m.err
	}
	if m.readErr != nil {
		return openbao.Secret{}, m.readErr
	}
	values, ok := m.values[path]
	if !ok {
		return openbao.Secret{}, openbao.ErrNotFound
	}
	return openbao.Secret{Values: values, UpdatedAt: time.Date(2026, 12, 28, 5, 0, 0, 0, time.UTC)}, nil
}

func (m *memSecrets) WriteKV(_ context.Context, path string, values map[string]string) (time.Time, error) {
	if m.err != nil {
		return time.Time{}, m.err
	}
	m.values[path] = values
	return time.Date(2026, 12, 28, 5, 0, 0, 0, time.UTC), nil
}

func (m *memSecrets) DeleteKV(_ context.Context, path string) error {
	if m.err != nil {
		return m.err
	}
	if _, ok := m.values[path]; !ok {
		return openbao.ErrNotFound
	}
	delete(m.values, path)
	return nil
}

func newCredentialServer(t *testing.T, secrets SecretStore) *Server {
	t.Helper()
	return newCredentialServerWithToken(t, secrets, "")
}

func newCredentialServerWithToken(t *testing.T, secrets SecretStore, token string) *Server {
	t.Helper()
	cfg := &config.Config{
		Engine:    config.EngineConfig{URL: "http://127.0.0.1:1"},
		PartnerNL: config.PartnerNLConfig{URL: "http://127.0.0.1:1"},
		Auth:      config.AuthConfig{Token: token},
	}
	store, _, err := modelcat.Open("")
	if err != nil {
		t.Fatalf("modelcat.Open: %v", err)
	}
	registry := tools.NewRegistry(true)
	tools.RegisterModels(registry, store)
	return NewAppServer(cfg, AppDependencies{Models: store, Tools: registry, Secrets: secrets})
}

func TestDockerHubCredentialRoutes(t *testing.T) {
	const path = "/aiapp/credentials/dockerhub"
	const token = "dckr_pat_test-only"
	secrets := &memSecrets{values: map[string]map[string]string{}}
	s := newCredentialServer(t, secrets)

	status := func(rec interface{ Bytes() []byte }) model.CredentialStatus {
		t.Helper()
		var st model.CredentialStatus
		if err := json.Unmarshal(rec.Bytes(), &st); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return st
	}

	rec := do(s, http.MethodGet, path, "")
	if rec.Code != http.StatusOK || status(rec.Body).Registered {
		t.Fatalf("GET before anything is registered = %d %s, want 200 and registered false", rec.Code, rec.Body)
	}
	if rec := do(s, http.MethodDelete, path, ""); rec.Code != http.StatusNotFound {
		t.Errorf("DELETE before anything is registered = %d, want 404", rec.Code)
	}

	// Registered with the spaces around both values cut off.
	rec = sendNodeJSON(s, http.MethodPut, path, `{"username":" myaccount ","token":"`+token+`\n"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT = %d %s, want 200", rec.Code, rec.Body)
	}
	if st := status(rec.Body); !st.Registered || st.Username != "myaccount" || st.UpdatedAt == nil {
		t.Errorf("PUT answered %+v, want registered, the user name and a time", st)
	}
	if strings.Contains(rec.Body.String(), token) {
		t.Error("PUT returned the token")
	}
	if got := secrets.values[openbao.DockerHubPath]; got["username"] != "myaccount" || got["token"] != token {
		t.Error("the account was not stored at the Docker Hub path as given")
	}

	rec = do(s, http.MethodGet, path, "")
	if st := status(rec.Body); rec.Code != http.StatusOK || !st.Registered || st.Username != "myaccount" {
		t.Errorf("GET = %d %s, want 200 with the registered user name", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), token) {
		t.Error("GET returned the token")
	}

	if rec := do(s, http.MethodDelete, path, ""); rec.Code != http.StatusOK {
		t.Errorf("DELETE = %d %s, want 200", rec.Code, rec.Body)
	}
	if rec := do(s, http.MethodGet, path, ""); status(rec.Body).Registered {
		t.Error("GET after DELETE still reports an account")
	}
}

func TestDockerHubCredentialIsValidated(t *testing.T) {
	const path = "/aiapp/credentials/dockerhub"
	secrets := &memSecrets{values: map[string]map[string]string{}}
	s := newCredentialServer(t, secrets)
	for name, body := range map[string]string{
		"malformed":         `{"username":`,
		"no user name":      `{"token":"t"}`,
		"no token":          `{"username":"u"}`,
		"blank token":       `{"username":"u","token":"   "}`,
		"space in the name": `{"username":"my account","token":"t"}`,
		"line in the token": `{"username":"u","token":"a\nb"}`,
		"too long":          `{"username":"u","token":"` + strings.Repeat("a", credentialFieldMax+1) + `"}`,
	} {
		if rec := sendNodeJSON(s, http.MethodPut, path, body); rec.Code != http.StatusBadRequest {
			t.Errorf("PUT %s = %d %s, want 400", name, rec.Code, rec.Body)
		}
	}
	if len(secrets.values) != 0 {
		t.Error("a refused account was stored")
	}
}

func TestDockerHubCredentialSaysTheKeyStoreCouldNotBeOpened(t *testing.T) {
	cfg := &config.Config{
		Engine:    config.EngineConfig{URL: "http://127.0.0.1:1"},
		PartnerNL: config.PartnerNLConfig{URL: "http://127.0.0.1:1"},
	}
	store, _, err := modelcat.Open("")
	if err != nil {
		t.Fatalf("modelcat.Open: %v", err)
	}
	// An OpenBao is configured, and its key store could not be opened.
	s := NewAppServer(cfg, AppDependencies{Models: store, Tools: tools.NewRegistry(true), KeyStoreFailed: true})
	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
		rec := sendNodeJSON(s, method, "/aiapp/credentials/dockerhub", `{"username":"u","token":"t"}`)
		body := rec.Body.String()
		if rec.Code != http.StatusServiceUnavailable || !strings.Contains(body, "AIAPP_VAULT_KEY_DIR") ||
			strings.Contains(body, "AIAPP_VAULT_ADDR") {
			t.Errorf("%s = %d %s, want 503 naming AIAPP_VAULT_KEY_DIR and not AIAPP_VAULT_ADDR", method, rec.Code, body)
		}
	}
}

func TestDockerHubCredentialWithoutAStore(t *testing.T) {
	const path = "/aiapp/credentials/dockerhub"

	// No OpenBao is configured.
	s := newCredentialServer(t, nil)
	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
		rec := sendNodeJSON(s, method, path, `{"username":"u","token":"t"}`)
		if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "AIAPP_VAULT_ADDR") {
			t.Errorf("%s with no OpenBao configured = %d %s, want 503 naming AIAPP_VAULT_ADDR", method, rec.Code, rec.Body)
		}
	}

	// OpenBao is configured and fails.
	for want, err := range map[int]error{
		http.StatusServiceUnavailable: openbao.ErrUnavailable,
		http.StatusBadGateway:         errors.New("POST /v1/secret/data/aiapp/dockerhub: Internal Server Error"),
	} {
		s := newCredentialServer(t, &memSecrets{err: err})
		for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
			if rec := sendNodeJSON(s, method, path, `{"username":"u","token":"t"}`); rec.Code != want {
				t.Errorf("%s when the store fails with %q = %d, want %d", method, err, rec.Code, want)
			}
		}
	}
}

func TestPutDockerHubCredentialAnswersFromWhatItStored(t *testing.T) {
	// OpenBao stops answering right after the account was stored.
	secrets := &memSecrets{values: map[string]map[string]string{}, readErr: openbao.ErrUnavailable}
	s := newCredentialServer(t, secrets)
	rec := sendNodeJSON(s, http.MethodPut, "/aiapp/credentials/dockerhub", `{"username":"myaccount","token":"t"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT = %d %s, want 200: the account was stored", rec.Code, rec.Body)
	}
	var st model.CredentialStatus
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !st.Registered || st.Username != "myaccount" || st.UpdatedAt == nil {
		t.Errorf("PUT answered %+v, want registered, the user name and a time", st)
	}
}

func TestDockerHubCredentialRoutesNeedTheBearerToken(t *testing.T) {
	const path = "/aiapp/credentials/dockerhub"
	secrets := &memSecrets{values: map[string]map[string]string{}}
	s := newCredentialServerWithToken(t, secrets, "operator-token")
	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
		if rec := sendNodeJSON(s, method, path, `{"username":"u","token":"t"}`); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s without the bearer token = %d, want 401", method, rec.Code)
		}
	}
	if len(secrets.values) != 0 {
		t.Error("an account was stored without the bearer token")
	}
	if rec := do(s, http.MethodGet, path, "Bearer operator-token"); rec.Code != http.StatusOK {
		t.Errorf("GET with the bearer token = %d, want 200", rec.Code)
	}
}

// TestCredentialFailuresDoNotNameTheOpenBao checks the message of a failure:
// it says what is wrong and leaves the address to the server log.
func TestCredentialFailuresDoNotNameTheOpenBao(t *testing.T) {
	const addr = "http://openbao.internal:8200"
	for _, tc := range []struct {
		err  error
		code int
		want string
	}{
		{fmt.Errorf("%w (%s)", openbao.ErrUnavailable, addr), http.StatusServiceUnavailable, "OpenBao does not answer"},
		{fmt.Errorf("%s: %w", addr, openbao.ErrForeign), http.StatusServiceUnavailable, "holds no unseal key for it"},
		{fmt.Errorf("the OpenBao key store cannot be written: %s", addr), http.StatusBadGateway, "see the server log"},
	} {
		s := newCredentialServer(t, &memSecrets{err: tc.err})
		for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
			rec := sendNodeJSON(s, method, "/aiapp/credentials/dockerhub", `{"username":"u","token":"t"}`)
			if body := rec.Body.String(); rec.Code != tc.code || !strings.Contains(body, tc.want) || strings.Contains(body, "openbao.internal") {
				t.Errorf("%s when the store fails with %q = %d %s, want %d with %q and no address", method, tc.err, rec.Code, body, tc.code, tc.want)
			}
		}
	}
}
