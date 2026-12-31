package openbao

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeBao answers the calls a Client makes the way OpenBao does: sealed
// until the unseal key it gave is sent back, 503 while sealed, 403 for
// another token.
type fakeBao struct {
	mu          sync.Mutex
	initialized bool
	sealed      bool
	unsealKey   string
	rootToken   string
	mounts      map[string]string // mount -> KV version
	secrets     map[string]map[string]any
	inits       int
	unseals     int
	// unsealPosts counts every unseal request, refused ones too.
	unsealPosts int
	// onInit, when set, is called once OpenBao is initialized and before it
	// answers.
	onInit func()
	// refuseInit makes the initialization fail.
	refuseInit bool
	// threshold and shares are what an initialized OpenBao reports; zero
	// stands for the one key AI-App initializes with.
	threshold, shares int
}

func newFakeBao() *fakeBao {
	return &fakeBao{sealed: true, mounts: map[string]string{}, secrets: map[string]map[string]any{}}
}

// restart seals it, as a restart of OpenBao does.
func (f *fakeBao) restart() {
	f.mu.Lock()
	f.sealed = true
	f.mu.Unlock()
}

// wipe makes it new again, as losing its data folder does.
func (f *fakeBao) wipe() {
	f.mu.Lock()
	f.initialized, f.sealed = false, true
	f.mounts, f.secrets = map[string]string{}, map[string]map[string]any{}
	f.mu.Unlock()
}

// fakeData is the data folder of a fakeBao.
type fakeData struct {
	unsealKey, rootToken string
	mounts               map[string]string
	secrets              map[string]map[string]any
}

func (f *fakeBao) data() fakeData {
	f.mu.Lock()
	defer f.mu.Unlock()
	return fakeData{f.unsealKey, f.rootToken, f.mounts, f.secrets}
}

// putBack restarts it on the data of another time.
func (f *fakeBao) putBack(d fakeData) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.initialized, f.sealed = true, true
	f.unsealKey, f.rootToken, f.mounts, f.secrets = d.unsealKey, d.rootToken, d.mounts, d.secrets
}

func (f *fakeBao) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	reply := func(code int, v any) {
		w.WriteHeader(code)
		if v != nil {
			_ = json.NewEncoder(w).Encode(v)
		}
	}
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)

	switch {
	case r.URL.Path == "/v1/sys/seal-status":
		t, n := 0, 0
		if f.initialized {
			t, n = max(f.threshold, 1), max(f.shares, 1)
		}
		reply(http.StatusOK, map[string]any{"initialized": f.initialized, "sealed": f.sealed, "t": t, "n": n})
		return
	case r.URL.Path == "/v1/sys/init":
		if f.initialized || f.refuseInit {
			reply(http.StatusBadRequest, nil)
			return
		}
		f.inits++
		f.initialized = true
		f.unsealKey = "unseal-" + strings.Repeat("k", f.inits)
		f.rootToken = "root-" + strings.Repeat("t", f.inits)
		if f.onInit != nil {
			f.onInit()
		}
		reply(http.StatusOK, map[string]any{"keys_base64": []string{f.unsealKey}, "root_token": f.rootToken})
		return
	case r.URL.Path == "/v1/sys/unseal":
		f.unsealPosts++
		if body["key"] != f.unsealKey {
			reply(http.StatusBadRequest, nil)
			return
		}
		f.unseals++
		f.sealed = false
		reply(http.StatusOK, map[string]bool{"sealed": false})
		return
	}

	if f.sealed {
		reply(http.StatusServiceUnavailable, nil)
		return
	}
	if r.Header.Get("X-Vault-Token") != f.rootToken {
		reply(http.StatusForbidden, nil)
		return
	}
	switch {
	case r.URL.Path == "/v1/sys/mounts":
		data := map[string]any{}
		for name, version := range f.mounts {
			data[name+"/"] = map[string]any{"type": "kv", "options": map[string]string{"version": version}}
		}
		reply(http.StatusOK, map[string]any{"data": data})
	case strings.HasPrefix(r.URL.Path, "/v1/sys/mounts/"):
		f.mounts[strings.TrimPrefix(r.URL.Path, "/v1/sys/mounts/")] = "2"
		reply(http.StatusNoContent, nil)
	case strings.HasPrefix(r.URL.Path, "/v1/secret/data/"):
		path := strings.TrimPrefix(r.URL.Path, "/v1/secret/data/")
		if r.Method == http.MethodPost {
			f.secrets[path], _ = body["data"].(map[string]any)
			reply(http.StatusOK, map[string]any{"data": map[string]string{"created_time": "2026-12-28T05:00:00Z"}})
			return
		}
		data, ok := f.secrets[path]
		if !ok {
			reply(http.StatusNotFound, nil)
			return
		}
		reply(http.StatusOK, map[string]any{"data": map[string]any{
			"data": data, "metadata": map[string]string{"created_time": "2026-12-28T05:00:00Z"}}})
	case strings.HasPrefix(r.URL.Path, "/v1/secret/metadata/"):
		path := strings.TrimPrefix(r.URL.Path, "/v1/secret/metadata/")
		if _, ok := f.secrets[path]; !ok {
			reply(http.StatusNotFound, nil)
			return
		}
		if r.Method == http.MethodDelete {
			delete(f.secrets, path)
			reply(http.StatusNoContent, nil)
			return
		}
		reply(http.StatusOK, map[string]any{})
	default:
		reply(http.StatusNotFound, nil)
	}
}

// memKeys is a Keys kept in memory. A set saveErr fails every Save, or the
// first saveFailures of them when that is set.
type memKeys struct {
	unsealKey, rootToken string
	// earlier are the pairs replaced since, latest first.
	earlier           []KeyPair
	checkErr, saveErr error
	saveFailures      int
}

func (m *memKeys) Check() error { return m.checkErr }

func (m *memKeys) Save(unsealKey, rootToken string) error {
	if m.saveErr != nil {
		if m.saveFailures == 0 {
			return m.saveErr
		}
		if m.saveFailures--; m.saveFailures == 0 {
			m.saveErr = nil
		}
		return errors.New("busy")
	}
	if m.unsealKey != "" {
		id := uint(len(m.earlier) + 2)
		m.earlier = append([]KeyPair{{ID: id, UnsealKey: m.unsealKey, RootToken: m.rootToken}}, m.earlier...)
	}
	m.unsealKey, m.rootToken = unsealKey, rootToken
	return nil
}

func (m *memKeys) Promote(id uint) error {
	for i, p := range m.earlier {
		if p.ID == id {
			m.earlier[i].UnsealKey, m.earlier[i].RootToken = m.unsealKey, m.rootToken
			m.unsealKey, m.rootToken = p.UnsealKey, p.RootToken
			return nil
		}
	}
	return errors.New("no such pair")
}

func (m *memKeys) Load() ([]KeyPair, error) {
	if m.unsealKey == "" {
		return nil, ErrNoKeys
	}
	return append([]KeyPair{{ID: 1, UnsealKey: m.unsealKey, RootToken: m.rootToken}}, m.earlier...), nil
}

func newTestClient(t *testing.T, keys Keys) (*Client, *fakeBao) {
	t.Helper()
	bao := newFakeBao()
	srv := httptest.NewServer(bao)
	t.Cleanup(srv.Close)
	return New(srv.URL+"/", keys), bao
}

func TestClientInitializesUnsealsAndKeepsSecrets(t *testing.T) {
	ctx := context.Background()
	keys := &memKeys{}
	c, bao := newTestClient(t, keys)

	// Nothing was prepared: the first write brings a new OpenBao up.
	if _, err := c.WriteKV(ctx, DockerHubPath, map[string]string{"username": "u", "token": "s3cret"}); err != nil {
		t.Fatalf("WriteKV on a new OpenBao: %v", err)
	}
	if bao.inits != 1 || bao.unseals != 1 || bao.mounts["secret"] != "2" {
		t.Errorf("inits %d, unseals %d, mounts %v; want one of each and KV v2 at secret", bao.inits, bao.unseals, bao.mounts)
	}
	if keys.unsealKey != bao.unsealKey || keys.rootToken != bao.rootToken {
		t.Error("the unseal key and the root token of the initialization were not saved")
	}
	secret, err := c.ReadKV(ctx, DockerHubPath)
	if err != nil {
		t.Fatalf("ReadKV: %v", err)
	}
	if secret.Values["username"] != "u" || secret.Values["token"] != "s3cret" {
		t.Errorf("ReadKV gave %d values, not the two written", len(secret.Values))
	}
	if want := time.Date(2026, 12, 28, 5, 0, 0, 0, time.UTC); !secret.UpdatedAt.Equal(want) {
		t.Errorf("UpdatedAt = %v, want %v", secret.UpdatedAt, want)
	}

	// Ready already: preparing again changes nothing.
	if err := c.Prepare(ctx); err != nil {
		t.Fatalf("Prepare when ready: %v", err)
	}
	if bao.inits != 1 || bao.unseals != 1 {
		t.Errorf("Prepare when ready initialized or unsealed again (inits %d, unseals %d)", bao.inits, bao.unseals)
	}

	// OpenBao restarts and comes back sealed: the next read unseals it.
	bao.restart()
	if _, err := c.ReadKV(ctx, DockerHubPath); err != nil {
		t.Fatalf("ReadKV after a restart of OpenBao: %v", err)
	}
	if bao.inits != 1 || bao.unseals != 2 {
		t.Errorf("after a restart: inits %d, unseals %d; want 1 and 2", bao.inits, bao.unseals)
	}

	// A new process with the same key store unseals without initializing.
	bao.restart()
	again := New(c.addr, keys)
	if !again.WaitReady(ctx) {
		t.Fatal("WaitReady of a new client reported not ready")
	}
	if bao.inits != 1 || bao.unseals != 3 {
		t.Errorf("a new client: inits %d, unseals %d; want 1 and 3", bao.inits, bao.unseals)
	}

	if err := c.DeleteKV(ctx, DockerHubPath); err != nil {
		t.Fatalf("DeleteKV: %v", err)
	}
	if _, err := c.ReadKV(ctx, DockerHubPath); !errors.Is(err, ErrNotFound) {
		t.Errorf("ReadKV after DeleteKV = %v, want ErrNotFound", err)
	}
	if err := c.DeleteKV(ctx, DockerHubPath); !errors.Is(err, ErrNotFound) {
		t.Errorf("DeleteKV of nothing = %v, want ErrNotFound", err)
	}
}

func TestClientSendsNoKeyToAnOpenBaoThatNeedsMoreThanOne(t *testing.T) {
	ctx := context.Background()
	keys := &memKeys{}
	c, bao := newTestClient(t, keys)
	if err := c.Prepare(ctx); err != nil {
		t.Fatalf("Prepare: %v", err)
	}

	// Sealed again, and now reporting two keys out of three.
	bao.mu.Lock()
	bao.sealed, bao.threshold, bao.shares = true, 2, 3
	posts := bao.unsealPosts
	bao.mu.Unlock()
	if err := c.Prepare(ctx); !errors.Is(err, ErrForeign) {
		t.Errorf("Prepare = %v, want ErrForeign", err)
	}
	if bao.unsealPosts != posts {
		t.Error("the unseal key was sent")
	}
}

func TestClientKeepsTheStoredKeyWhenASecondInitializationFails(t *testing.T) {
	ctx := context.Background()
	keys := &memKeys{}
	c, bao := newTestClient(t, keys)
	if err := c.Prepare(ctx); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	old := keys.unsealKey

	bao.wipe()
	bao.refuseInit = true
	if err := c.Prepare(ctx); err == nil {
		t.Fatal("Prepare = nil, want the failure to initialize")
	}
	if keys.unsealKey != old {
		t.Error("the stored key was removed although nothing was initialized")
	}
}

func TestClientKeepsTheOldKeyWhenTheKeyOfASecondInitializationIsNotSaved(t *testing.T) {
	ctx := context.Background()
	keys := &memKeys{}
	c, bao := newTestClient(t, keys)
	if err := c.Prepare(ctx); err != nil {
		t.Fatalf("Prepare: %v", err)
	}

	first := bao.data()
	bao.wipe()
	saveErr := errors.New("disk full")
	keys.saveErr = saveErr
	if err := c.Prepare(ctx); !errors.Is(err, saveErr) {
		t.Fatalf("Prepare = %v, want the failure to save the new key", err)
	}
	if err := c.Prepare(ctx); !errors.Is(err, ErrForeign) {
		t.Errorf("Prepare afterwards = %v, want ErrForeign: no stored key opens it", err)
	}

	// The key of the first data is still there for it.
	bao.putBack(first)
	if err := c.Prepare(ctx); err != nil {
		t.Errorf("Prepare with the first data back = %v, want ready", err)
	}
}

func TestClientOpensTheDataOfAnEarlierInitializationPutBack(t *testing.T) {
	ctx := context.Background()
	store, err := openKeyStore(t.TempDir(), testKeyBits)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	c, bao := newTestClient(t, store)
	if _, err := c.WriteKV(ctx, DockerHubPath, map[string]string{"username": "first"}); err != nil {
		t.Fatalf("WriteKV: %v", err)
	}
	first := bao.data()

	bao.wipe()
	if _, err := c.WriteKV(ctx, DockerHubPath, map[string]string{"username": "second"}); err != nil {
		t.Fatalf("WriteKV after the data was lost: %v", err)
	}
	second := bao.data()

	for _, step := range []struct {
		data fakeData
		want string
	}{{first, "first"}, {second, "second"}, {first, "first"}} {
		bao.putBack(step.data)
		secret, err := c.ReadKV(ctx, DockerHubPath)
		if err != nil || secret.Values["username"] != step.want {
			t.Fatalf("ReadKV with the %s data back = %q, %v", step.want, secret.Values["username"], err)
		}
		// The pair that opened it is the current one from now on.
		posts := bao.unsealPosts
		bao.restart()
		if err := New(c.addr, store).Prepare(ctx); err != nil {
			t.Fatalf("Prepare of a new client: %v", err)
		}
		if got := bao.unsealPosts - posts; got != 1 {
			t.Errorf("a restart after the %s data was back took %d unseal requests, want 1", step.want, got)
		}
	}
	if bao.inits != 2 {
		t.Errorf("inits = %d, want 2", bao.inits)
	}
}

func TestClientInitializesAgainWhenTheDataOfOpenBaoIsLost(t *testing.T) {
	ctx := context.Background()
	keys := &memKeys{}
	c, bao := newTestClient(t, keys)
	if _, err := c.WriteKV(ctx, DockerHubPath, map[string]string{"username": "u"}); err != nil {
		t.Fatalf("WriteKV: %v", err)
	}
	old := keys.unsealKey

	bao.wipe()
	if _, err := c.ReadKV(ctx, DockerHubPath); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ReadKV after the data was lost = %v, want ErrNotFound from a new, empty OpenBao", err)
	}
	if bao.inits != 2 || keys.unsealKey == old || keys.unsealKey != bao.unsealKey {
		t.Errorf("inits %d, key replaced %v; want a second initialization whose key is saved",
			bao.inits, keys.unsealKey != old)
	}
}

func TestClientGivesTheInitializationLongerThanItsOtherCalls(t *testing.T) {
	keys := &memKeys{}
	c, bao := newTestClient(t, keys)
	c.http.Timeout = 300 * time.Millisecond
	bao.onInit = func() { time.Sleep(2 * c.http.Timeout) }
	if err := c.Prepare(context.Background()); err != nil {
		t.Fatalf("Prepare = %v, want the slow initialization waited for", err)
	}
	if keys.unsealKey != bao.unsealKey {
		t.Error("the unseal key was not saved")
	}
}

func TestCloseWaitsForAnInitializationToSaveItsKey(t *testing.T) {
	keys := &memKeys{}
	c, bao := newTestClient(t, keys)
	reached, release := make(chan struct{}), make(chan struct{})
	// Released at the end too, so that a failure does not leave the request
	// to the fake hanging.
	var once sync.Once
	letGo := func() { once.Do(func() { close(release) }) }
	defer letGo()
	bao.onInit = func() {
		close(reached)
		<-release
	}
	prepared := make(chan error, 1)
	go func() { prepared <- c.Prepare(context.Background()) }()
	<-reached

	if c.Close(50 * time.Millisecond) {
		t.Fatal("Close = true while OpenBao was being initialized")
	}
	closed := make(chan bool, 1)
	go func() { closed <- c.Close(5 * time.Second) }()
	letGo()
	if !<-closed {
		t.Fatal("Close = false, want it to wait for the initialization")
	}
	<-prepared
	if keys.unsealKey == "" || keys.unsealKey != bao.unsealKey {
		t.Error("the unseal key was not saved before Close returned")
	}
	if _, err := c.ReadKV(context.Background(), DockerHubPath); !errors.Is(err, ErrClosed) {
		t.Errorf("ReadKV after Close = %v, want ErrClosed", err)
	}
}

func TestClientDoesNotInitializeWhenTheKeyCannotBeSaved(t *testing.T) {
	ctx := context.Background()
	keys := &memKeys{checkErr: errors.New("read-only")}
	c, bao := newTestClient(t, keys)
	if err := c.Prepare(ctx); err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Fatalf("Prepare = %v, want the error of the key store", err)
	}
	if bao.inits != 0 {
		t.Error("OpenBao was initialized although its key could not be saved")
	}

	// The check passed and the save still failed: the error says what to do.
	keys.checkErr, keys.saveErr = nil, errors.New("disk full")
	err := c.Prepare(ctx)
	if err == nil || !strings.Contains(err.Error(), "empty its data folder") || !strings.Contains(err.Error(), "disk full") {
		t.Errorf("Prepare = %v, want it to say that the key was not saved and what to do", err)
	}
}

func TestClientSavesTheKeyOfAnInitializationItsCallerLeft(t *testing.T) {
	keys := &memKeys{}
	c, bao := newTestClient(t, keys)
	// The caller hangs up the moment OpenBao is initialized, before its
	// answer with the unseal key is read.
	ctx, cancel := context.WithCancel(context.Background())
	bao.onInit = cancel
	if err := c.Prepare(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Prepare = %v, want it to end with its context", err)
	}
	// The next caller finds an OpenBao it can open: it waits for what the
	// first one started.
	if err := c.Prepare(context.Background()); err != nil {
		t.Fatalf("Prepare after the caller left = %v, want ready", err)
	}
	if bao.inits != 1 || keys.unsealKey != bao.unsealKey || keys.rootToken != bao.rootToken {
		t.Fatalf("inits %d, key saved %v; want the key of the one initialization saved although the caller left",
			bao.inits, keys.unsealKey == bao.unsealKey)
	}
	if bao.sealed {
		t.Error("OpenBao was left sealed")
	}
}

func TestClientTriesAgainToSaveTheKey(t *testing.T) {
	keys := &memKeys{saveErr: errors.New("busy"), saveFailures: saveAttempts - 1}
	c, bao := newTestClient(t, keys)
	if err := c.Prepare(context.Background()); err != nil {
		t.Fatalf("Prepare = %v, want ready after the save was tried again", err)
	}
	if keys.unsealKey != bao.unsealKey {
		t.Error("the unseal key was not saved")
	}
}

func TestClientLeavesAnOpenBaoItDidNotInitialize(t *testing.T) {
	ctx := context.Background()
	c, bao := newTestClient(t, &memKeys{})
	bao.initialized, bao.unsealKey, bao.rootToken = true, "theirs", "theirs"
	if err := c.Prepare(ctx); !errors.Is(err, ErrForeign) {
		t.Fatalf("Prepare = %v, want ErrForeign", err)
	}
	if _, err := c.ReadKV(ctx, DockerHubPath); !errors.Is(err, ErrForeign) {
		t.Errorf("ReadKV = %v, want ErrForeign", err)
	}
	if bao.inits != 0 || bao.unseals != 0 {
		t.Error("an OpenBao initialized by something else was touched")
	}
}

func TestClientReportsAnOpenBaoThatDoesNotAnswer(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	addr := srv.URL
	srv.Close()
	c := New(addr, &memKeys{})
	if _, err := c.ReadKV(context.Background(), DockerHubPath); !errors.Is(err, ErrUnavailable) {
		t.Errorf("ReadKV = %v, want ErrUnavailable", err)
	}

	// WaitReady gives up when its context ends.
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if c.WaitReady(ctx) {
		t.Error("WaitReady reported ready for an OpenBao that does not answer")
	}
}

func TestClientRefusesAMountThatIsNotKVv2(t *testing.T) {
	c, bao := newTestClient(t, &memKeys{})
	bao.mounts["secret"] = "1"
	if err := c.Prepare(context.Background()); err == nil || !strings.Contains(err.Error(), "not a KV v2") {
		t.Errorf("Prepare = %v, want it to refuse a KV v1 mount at secret/", err)
	}
}

// TestCallersDoNotQueueBehindAnOpenBaoThatHangs has an OpenBao that takes
// connections and never answers: callers share the wait for it, one with a
// deadline leaves at its deadline, and Close does not wait for it.
func TestCallersDoNotQueueBehindAnOpenBaoThatHangs(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	c := New("http://"+l.Addr().String(), &memKeys{})
	const timeout = time.Second
	c.http.Timeout = timeout

	start := time.Now()
	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() {
			if _, err := c.ReadKV(context.Background(), DockerHubPath); !errors.Is(err, ErrUnavailable) {
				t.Errorf("ReadKV = %v, want ErrUnavailable", err)
			}
		})
	}
	wg.Go(func() {
		ctx, cancel := context.WithTimeout(context.Background(), timeout/10)
		defer cancel()
		if _, err := c.ReadKV(ctx, DockerHubPath); err == nil {
			t.Error("ReadKV with a deadline = nil error")
		}
		if took := time.Since(start); took > timeout/2 {
			t.Errorf("a caller with a deadline of %s returned after %s", timeout/10, took)
		}
	})
	wg.Wait()
	if took := time.Since(start); took > 2*timeout {
		t.Errorf("6 callers at once took %s, want about the %s of one", took, timeout)
	}

	go func() { _, _ = c.ReadKV(context.Background(), DockerHubPath) }()
	time.Sleep(timeout / 10)
	start = time.Now()
	if !c.Close(5*time.Second) || time.Since(start) > timeout/2 {
		t.Errorf("Close with nothing being initialized took %s", time.Since(start))
	}
}

// TestAKVCallDoesNotHoldUpAnother answers one read late: another read and
// Close go on meanwhile.
func TestAKVCallDoesNotHoldUpAnother(t *testing.T) {
	bao := newFakeBao()
	reached, release := make(chan struct{}), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/slow") {
			close(reached)
			<-release
		}
		bao.ServeHTTP(w, r)
	}))
	defer srv.Close()
	c := New(srv.URL, &memKeys{})
	if err := c.Prepare(context.Background()); err != nil {
		t.Fatal(err)
	}
	slow := make(chan error, 1)
	go func() {
		_, err := c.ReadKV(context.Background(), "slow")
		slow <- err
	}()
	<-reached

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := c.ReadKV(ctx, DockerHubPath); !errors.Is(err, ErrNotFound) {
		t.Errorf("ReadKV beside a slow one = %v, want its answer", err)
	}
	if !c.Close(time.Second) {
		t.Error("Close = false with nothing being initialized")
	}
	close(release)
	if err := <-slow; !errors.Is(err, ErrNotFound) {
		t.Errorf("the slow ReadKV = %v, want its answer although Close was called", err)
	}
}

// TestClientSendsNothingToAProxy runs itself again with a proxy in its
// environment, which net/http reads once per process.
func TestClientSendsNothingToAProxy(t *testing.T) {
	if addr := os.Getenv("OPENBAO_TEST_ADDR"); addr != "" {
		// Both calls end at once: the name does not resolve.
		c := New(addr, &memKeys{})
		_, _ = c.ReadKV(context.Background(), DockerHubPath)
		_, _, _ = c.initialize(context.Background())
		return
	}
	var proxied atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		proxied.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer proxy.Close()
	cmd := exec.Command(os.Args[0], "-test.run=^TestClientSendsNothingToAProxy$")
	cmd.Env = append(os.Environ(), "OPENBAO_TEST_ADDR=http://openbao.invalid:8200", "HTTP_PROXY="+proxy.URL, "http_proxy="+proxy.URL)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if n := proxied.Load(); n != 0 {
		t.Errorf("the proxy was sent %d requests, want none", n)
	}
}
