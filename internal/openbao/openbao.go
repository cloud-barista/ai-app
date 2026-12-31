// Package openbao keeps secrets in the key-value store (KV v2) of an OpenBao
// that AI-App runs for itself.
//
// AI-App looks after that OpenBao: it initializes it, unseals it after every
// restart and turns the KV v2 engine on, so that nobody has to run anything
// on the host. The unseal key and the root token that the initialization
// gives are kept in a KeyStore. The approach is the one cm-honeybee takes.
package openbao

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
)

// kvMount is the KV v2 mount the secrets are kept in.
const kvMount = "secret"

// DockerHubPath is where the Docker Hub account is kept, with the keys
// "username" and "token".
const DockerHubPath = "aiapp/dockerhub"

// Reasons a call gave nothing. Callers go on without the secret and say
// which it was.
var (
	// ErrUnavailable means OpenBao gave no answer.
	ErrUnavailable = errors.New("OpenBao does not answer")
	// ErrSealed means OpenBao runs but stayed sealed.
	ErrSealed = errors.New("OpenBao is sealed")
	// ErrNotFound means nothing is stored at the path.
	ErrNotFound = errors.New("no secret at the path")
	// ErrDenied means OpenBao refused the root token AI-App holds.
	ErrDenied = errors.New("OpenBao refused the token")
	// ErrForeign means OpenBao is initialized and AI-App holds no unseal key
	// for it: something else initialized it, or the key store was lost.
	ErrForeign = errors.New("OpenBao is initialized, but AI-App holds no unseal key for it: " +
		"it was initialized by something else, or the key store was lost")
	// ErrClosed means Close was called: AI-App is shutting down.
	ErrClosed = errors.New("the OpenBao client is closed")
)

// maxBody bounds a response body read into memory.
const maxBody = 1 << 20

// retryInterval is how long WaitReady waits between two attempts.
const retryInterval = 3 * time.Second

// Bounds of the one step that must not be cut short, from the request that
// initializes OpenBao to its unseal key being saved.
const (
	initTimeout    = 30 * time.Second
	saveAttempts   = 3
	saveRetryDelay = 200 * time.Millisecond
)

// Keys is where a Client keeps what the initialization of OpenBao gives. A
// KeyStore is one.
type Keys interface {
	// Check reports whether a Save would succeed.
	Check() error
	// Save makes the two the current pair and keeps those saved before.
	Save(unsealKey, rootToken string) error
	// Promote makes the pair with id the current one.
	Promote(id uint) error
	// Load returns every pair saved, the current one first. It returns
	// ErrNoKeys when nothing was saved.
	Load() ([]KeyPair, error)
}

// KeyPair is what one initialization of OpenBao gave.
type KeyPair struct {
	// ID names the pair to Promote.
	ID        uint
	UnsealKey string
	RootToken string
}

// Secret is what is stored at one path.
type Secret struct {
	// Values are the keys and values. Values that are not strings are left
	// out.
	Values map[string]string
	// UpdatedAt is when the secret was last written.
	UpdatedAt time.Time
}

// Client looks after one OpenBao and reads and writes its secrets.
type Client struct {
	addr string
	http *http.Client
	// initHTTP sends the request that initializes OpenBao. It has no timeout
	// of its own: initTimeout bounds that request.
	initHTTP *http.Client
	keys     Keys

	// life ends with Close, and with it the bring-up in progress.
	life context.Context
	stop context.CancelFunc

	// mu guards the fields below. No call to OpenBao is made while it is
	// held.
	mu sync.Mutex
	// running is the bring-up in progress, nil when there is none.
	running *bringUp
	// up is the last bring-up when it found OpenBao ready and no call was
	// refused since, nil otherwise.
	up *bringUp
	// closed is set by Close.
	closed bool
}

// bringUp is one run of prepare, shared by every caller that needs OpenBao
// while it runs. token and err are set before done is closed.
type bringUp struct {
	done chan struct{}
	// token is the root token.
	token string
	err   error
}

// New returns a client for the OpenBao at addr that keeps its unseal key in
// keys.
func New(addr string, keys Keys) *Client {
	life, stop := context.WithCancel(context.Background())
	// OpenBao is asked directly whatever HTTP_PROXY says: the requests carry
	// the unseal key, the root token and the secrets in plain text.
	direct := http.DefaultTransport.(*http.Transport).Clone()
	direct.Proxy = nil
	return &Client{
		life:     life,
		stop:     stop,
		addr:     strings.TrimRight(addr, "/"),
		http:     &http.Client{Timeout: 10 * time.Second, Transport: direct},
		initHTTP: &http.Client{Transport: direct},
		keys:     keys,
	}
}

// Close makes every later call fail with ErrClosed, stops the bring-up in
// progress and waits up to timeout for it to end. An initialization of
// OpenBao is not stopped but waited for, the saving of its unseal key
// included. It reports whether no bring-up was left in progress. A read or
// write of a secret that was already sent goes on. Call it before the Keys
// are closed and the process ends: an OpenBao that was initialized and whose
// key was not saved cannot be opened.
func (c *Client) Close(timeout time.Duration) bool {
	c.mu.Lock()
	c.closed = true
	running := c.running
	c.mu.Unlock()
	c.stop()
	if running == nil {
		return true
	}
	select {
	case <-running.done:
		return true
	case <-time.After(timeout):
		return false
	}
}

// WaitReady brings OpenBao up, trying again until it is ready or ctx ends,
// and reports whether it is ready. It logs every change of what stands in
// the way. Reads and writes do not need it: each brings OpenBao up itself when it has to. It is there so that
// OpenBao is unsealed soon after a start and the log says how that went.
func (c *Client) WaitReady(ctx context.Context) bool {
	last := ""
	for attempt := 0; ; attempt++ {
		err := c.Prepare(ctx)
		if err == nil {
			log.Info().Str("openbao", c.addr).Msg("OpenBao is ready: initialized, unsealed, KV v2 at secret/")
			return true
		}
		if ctx.Err() != nil {
			return false
		}
		// Every change, and every tenth attempt so that a state that stays
		// is still seen.
		if reason := err.Error(); reason != last || attempt%10 == 0 {
			log.Warn().Str("openbao", c.addr).Msg("OpenBao is not ready: " + reason)
			last = reason
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(retryInterval):
		}
	}
}

// Prepare brings OpenBao to where secrets can be read and written: it
// initializes it when it is new, unseals it when it is sealed and turns the
// KV v2 engine on when it is off. It changes nothing when all of that is done.
//
// It returns when ctx ends, and what it started goes on for the next caller.
func (c *Client) Prepare(ctx context.Context) error {
	c.mu.Lock()
	c.up = nil
	c.mu.Unlock()
	_, err := c.ready(ctx)
	return err
}

// ready returns the bring-up that found OpenBao ready. When there is none it
// waits for the one in progress, or starts one, until ctx ends.
func (c *Client) ready(ctx context.Context) (*bringUp, error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, ErrClosed
	}
	if c.up != nil {
		defer c.mu.Unlock()
		return c.up, nil
	}
	run := c.running
	if run == nil {
		run = &bringUp{done: make(chan struct{})}
		c.running = run
		go c.runBringUp(run)
	}
	c.mu.Unlock()

	select {
	case <-run.done:
		return run, run.err
	case <-ctx.Done():
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, ctx.Err())
	}
}

// runBringUp runs prepare for run and gives its result to those that wait.
func (c *Client) runBringUp(run *bringUp) {
	run.token, run.err = c.prepare(c.life)
	c.mu.Lock()
	c.running = nil
	if run.err == nil {
		c.up = run
	} else if c.closed {
		run.err = ErrClosed
	}
	c.mu.Unlock()
	close(run.done)
}

// refused makes the next call bring OpenBao up again, unless that was done
// since up was.
func (c *Client) refused(up *bringUp) {
	c.mu.Lock()
	if c.up == up {
		c.up = nil
	}
	c.mu.Unlock()
}

// prepare does what Prepare says and returns the root token. One runs at a
// time.
func (c *Client) prepare(ctx context.Context) (string, error) {
	state, err := c.sealStatus(ctx)
	if err != nil {
		return "", err
	}

	if !state.Initialized {
		// OpenBao gives the unseal key once, so the place it goes to is
		// tried before the key exists.
		if err := c.keys.Check(); err != nil {
			return "", err
		}
		if _, err := c.keys.Load(); err == nil {
			log.Warn().Str("openbao", c.addr).Msg("OpenBao is new although an unseal key is stored: " +
				"its data is missing. It is initialized again and holds no secrets. The stored key " +
				"is kept beside the new one and opens the data when it is put back")
		}
		if err := c.initializeAndSave(ctx); err != nil {
			return "", err
		}
		log.Info().Str("openbao", c.addr).Msg("OpenBao was initialized, and its unseal key and root token were stored")
		state.Sealed = true
	} else if state.Threshold != 1 || state.Shares != 1 {
		// AI-App initializes with one unseal key. Another number means
		// something else initialized this OpenBao: the key is not sent to it.
		return "", ErrForeign
	}

	pairs, err := c.keys.Load()
	if errors.Is(err, ErrNoKeys) {
		return "", ErrForeign
	}
	if err != nil {
		return "", err
	}
	// The current pair is tried first. An earlier one opens the OpenBao when
	// data that was missing at an initialization was put back since.
	refusal := ErrForeign
	for i, pair := range pairs {
		if state.Sealed {
			err := c.unseal(ctx, pair.UnsealKey)
			if errors.Is(err, errKeyRefused) {
				continue
			}
			if err != nil {
				return "", fmt.Errorf("unsealing OpenBao: %w", err)
			}
			state.Sealed = false
			log.Info().Str("openbao", c.addr).Msg("OpenBao was unsealed")
		}
		err := c.ensureKV(ctx, pair.RootToken)
		if errors.Is(err, ErrDenied) {
			refusal = ErrDenied
			continue
		}
		if err != nil {
			return "", err
		}
		if i > 0 {
			log.Warn().Str("openbao", c.addr).Msg("OpenBao holds the data of an earlier initialization again: " +
				"it was opened with the key kept for it")
			if err := c.keys.Promote(pair.ID); err != nil {
				log.Error().Err(err).Str("openbao", c.addr).
					Msg("The key that opened OpenBao stays an earlier one: it is tried after the current one")
			}
		}
		return pair.RootToken, nil
	}
	return "", refusal
}

// initializeAndSave initializes OpenBao and saves the unseal key it gives.
// OpenBao gives that key once, so the step does not end with ctx once it has
// begun: a client closed after OpenBao was initialized and before its key was
// saved would leave an OpenBao nothing can open.
func (c *Client) initializeAndSave(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// initTimeout alone bounds the request: the timeout of the other calls
	// is shorter than a slow disk may take, and giving up on an OpenBao that
	// goes on to finish loses its key.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), initTimeout)
	defer cancel()
	unsealKey, rootToken, err := c.initialize(ctx)
	if err != nil {
		return fmt.Errorf("initializing OpenBao: %w", err)
	}
	for attempt := 1; ; attempt++ {
		if err = c.keys.Save(unsealKey, rootToken); err == nil {
			return nil
		}
		if attempt == saveAttempts {
			err = fmt.Errorf("OpenBao was initialized but its unseal key was not saved, so it cannot be "+
				"unsealed again: empty its data folder and start over: %w", err)
			// Logged here too: whoever waited may be gone.
			log.Error().Err(err).Str("openbao", c.addr).Msg("The unseal key of OpenBao was lost")
			return err
		}
		time.Sleep(saveRetryDelay)
	}
}

// sealState is the part of GET /v1/sys/seal-status that is used.
type sealState struct {
	Initialized bool `json:"initialized"`
	Sealed      bool `json:"sealed"`
	// Threshold and Shares are how many unseal keys open it, out of how many.
	Threshold int `json:"t"`
	Shares    int `json:"n"`
}

func (c *Client) sealStatus(ctx context.Context) (sealState, error) {
	var state sealState
	status, body, err := c.call(ctx, http.MethodGet, "/v1/sys/seal-status", "", nil)
	if err != nil {
		return state, err
	}
	if status != http.StatusOK {
		return state, fmt.Errorf("GET /v1/sys/seal-status: %s", http.StatusText(status))
	}
	if err := json.Unmarshal(body, &state); err != nil {
		return state, fmt.Errorf("GET /v1/sys/seal-status: decode: %w", err)
	}
	return state, nil
}

// initialize initializes OpenBao with one unseal key, which is what lets
// AI-App unseal it with nobody present.
func (c *Client) initialize(ctx context.Context) (unsealKey, rootToken string, err error) {
	status, body, err := c.send(ctx, c.initHTTP, http.MethodPost, "/v1/sys/init", "",
		map[string]int{"secret_shares": 1, "secret_threshold": 1})
	if err != nil {
		return "", "", err
	}
	if status != http.StatusOK {
		return "", "", fmt.Errorf("POST /v1/sys/init: %s", http.StatusText(status))
	}
	var out struct {
		Keys      []string `json:"keys_base64"`
		RootToken string   `json:"root_token"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return "", "", fmt.Errorf("POST /v1/sys/init: decode: %w", err)
	}
	if len(out.Keys) == 0 || out.Keys[0] == "" || out.RootToken == "" {
		return "", "", errors.New("POST /v1/sys/init: the answer holds no unseal key or no root token")
	}
	return out.Keys[0], out.RootToken, nil
}

// errKeyRefused means the unseal key is not the one of this OpenBao.
var errKeyRefused = errors.New("OpenBao refused the unseal key")

func (c *Client) unseal(ctx context.Context, unsealKey string) error {
	status, body, err := c.call(ctx, http.MethodPost, "/v1/sys/unseal", "", map[string]string{"key": unsealKey})
	if err != nil {
		return err
	}
	if status == http.StatusBadRequest {
		return errKeyRefused
	}
	if status != http.StatusOK {
		return fmt.Errorf("POST /v1/sys/unseal: %s", http.StatusText(status))
	}
	var state sealState
	if err := json.Unmarshal(body, &state); err != nil {
		return fmt.Errorf("POST /v1/sys/unseal: decode: %w", err)
	}
	if state.Sealed {
		return ErrSealed
	}
	return nil
}

// ensureKV turns the KV v2 engine on at kvMount when nothing is mounted
// there.
func (c *Client) ensureKV(ctx context.Context, token string) error {
	var status int
	var body []byte
	var err error
	// For a moment after it is unsealed OpenBao answers 5xx.
	for attempt := 0; attempt < 10; attempt++ {
		status, body, err = c.call(ctx, http.MethodGet, "/v1/sys/mounts", token, nil)
		if err != nil {
			return err
		}
		if status < http.StatusInternalServerError {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}
	switch status {
	case http.StatusOK:
	case http.StatusForbidden:
		return ErrDenied
	case http.StatusServiceUnavailable:
		return ErrSealed
	default:
		return fmt.Errorf("GET /v1/sys/mounts: %s", http.StatusText(status))
	}
	var mounts struct {
		Data map[string]struct {
			Type    string            `json:"type"`
			Options map[string]string `json:"options"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &mounts); err != nil {
		return fmt.Errorf("GET /v1/sys/mounts: decode: %w", err)
	}
	if mount, ok := mounts.Data[kvMount+"/"]; ok {
		if mount.Type != "kv" || mount.Options["version"] != "2" {
			return fmt.Errorf("%s/ of OpenBao is not a KV v2 engine", kvMount)
		}
		return nil
	}
	status, _, err = c.call(ctx, http.MethodPost, "/v1/sys/mounts/"+kvMount, token,
		map[string]any{"type": "kv", "options": map[string]string{"version": "2"}})
	if err != nil {
		return err
	}
	if status != http.StatusOK && status != http.StatusNoContent {
		return fmt.Errorf("POST /v1/sys/mounts/%s: %s", kvMount, http.StatusText(status))
	}
	return nil
}

// ReadKV returns what is stored at path of the KV v2 mount, such as
// DockerHubPath.
func (c *Client) ReadKV(ctx context.Context, path string) (Secret, error) {
	body, err := c.do(ctx, http.MethodGet, "/v1/"+kvMount+"/data/"+path, nil)
	if err != nil {
		return Secret{}, err
	}
	var out struct {
		Data struct {
			Data     map[string]any `json:"data"`
			Metadata struct {
				CreatedTime time.Time `json:"created_time"`
			} `json:"metadata"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return Secret{}, fmt.Errorf("reading %s: decode: %w", path, err)
	}
	secret := Secret{Values: make(map[string]string, len(out.Data.Data)), UpdatedAt: out.Data.Metadata.CreatedTime}
	for k, v := range out.Data.Data {
		if s, ok := v.(string); ok {
			secret.Values[k] = s
		}
	}
	return secret, nil
}

// WriteKV stores values at path of the KV v2 mount, in place of what was
// there, and returns when OpenBao says it stored them. The time is zero when
// the answer does not say.
func (c *Client) WriteKV(ctx context.Context, path string, values map[string]string) (time.Time, error) {
	body, err := c.do(ctx, http.MethodPost, "/v1/"+kvMount+"/data/"+path, map[string]any{"data": values})
	if err != nil {
		return time.Time{}, err
	}
	var out struct {
		Data struct {
			CreatedTime time.Time `json:"created_time"`
		} `json:"data"`
	}
	// The values are stored whatever the answer looks like.
	_ = json.Unmarshal(body, &out)
	return out.Data.CreatedTime, nil
}

// DeleteKV removes what is stored at path of the KV v2 mount, every version
// of it. It returns ErrNotFound when nothing was there.
func (c *Client) DeleteKV(ctx context.Context, path string) error {
	// Deleting the metadata of a path that holds nothing succeeds too, so
	// the path is read first to tell the caller which it was.
	if _, err := c.do(ctx, http.MethodGet, "/v1/"+kvMount+"/metadata/"+path, nil); err != nil {
		return err
	}
	_, err := c.do(ctx, http.MethodDelete, "/v1/"+kvMount+"/metadata/"+path, nil)
	return err
}

// do sends one call with the root token and returns the body of a 2xx
// answer. OpenBao is brought up first when it was not found ready yet, and
// once more when it answers that it is sealed or refuses the token: it was
// restarted, or its data was lost, since the last call.
func (c *Client) do(ctx context.Context, method, path string, payload any) ([]byte, error) {
	for attempt := 0; ; attempt++ {
		up, err := c.ready(ctx)
		if err != nil {
			return nil, err
		}
		status, body, err := c.call(ctx, method, path, up.token, payload)
		if err != nil {
			return nil, err
		}
		switch {
		case status >= 200 && status < 300:
			return body, nil
		case status == http.StatusNotFound:
			return nil, ErrNotFound
		case status == http.StatusServiceUnavailable || status == http.StatusForbidden:
			c.refused(up)
			if attempt == 0 {
				continue
			}
			if status == http.StatusForbidden {
				return nil, ErrDenied
			}
			return nil, ErrSealed
		default:
			return nil, fmt.Errorf("%s %s: %s", method, path, http.StatusText(status))
		}
	}
}

// call sends one request and returns the status and the body. token may be
// empty. An OpenBao that gives no answer is ErrUnavailable.
func (c *Client) call(ctx context.Context, method, path, token string, payload any) (int, []byte, error) {
	return c.send(ctx, c.http, method, path, token, payload)
}

// send is call with the HTTP client to send with.
func (c *Client) send(ctx context.Context, client *http.Client, method, path, token string, payload any) (int, []byte, error) {
	var reader io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return 0, nil, err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.addr+path, reader)
	if err != nil {
		return 0, nil, err
	}
	if token != "" {
		req.Header.Set("X-Vault-Token", token)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("%w (%s)", ErrUnavailable, c.addr)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return 0, nil, fmt.Errorf("%w (%s)", ErrUnavailable, c.addr)
	}
	return resp.StatusCode, body, nil
}
