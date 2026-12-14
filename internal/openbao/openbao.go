// Package openbao reads secrets from the key-value store (KV v2) of OpenBao.
//
// AI-App only reads: the credentials are put there by the scripts in
// init/openbao, with a token that can write. The token AI-App is given can
// read secret/data/aiapp/* and nothing else.
package openbao

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// kvMount is the KV v2 mount the secrets are kept in.
const kvMount = "secret"

// DockerHubPath is where the Docker Hub account is kept, with the keys
// "username" and "token".
const DockerHubPath = "aiapp/dockerhub"

// Reasons a read gave no secret. Each is something an operator fixes
// outside AI-App, so callers go on without the secret and say which it was.
var (
	// ErrSealed means OpenBao runs but is sealed, as it is after every
	// restart until init/openbao/openbao-unseal.sh is run.
	ErrSealed = errors.New("OpenBao is sealed")
	// ErrNotFound means nothing is stored at the path.
	ErrNotFound = errors.New("no secret at the path")
	// ErrDenied means the token is not accepted: it expired, or its policy
	// does not cover the path.
	ErrDenied = errors.New("OpenBao refused the token")
)

// maxBody bounds a response body read into memory.
const maxBody = 1 << 20

// Client reads from one OpenBao.
type Client struct {
	addr  string
	token string
	http  *http.Client
}

// New returns a client for the OpenBao at addr that reads with token.
func New(addr, token string) *Client {
	return &Client{
		addr:  strings.TrimRight(addr, "/"),
		token: token,
		http:  &http.Client{Timeout: 10 * time.Second},
	}
}

// ReadKV returns the keys and values stored at path of the KV v2 mount,
// such as DockerHubPath. Values that are not strings are left out.
func (c *Client) ReadKV(ctx context.Context, path string) (map[string]string, error) {
	u := c.addr + "/v1/" + kvMount + "/data/" + path
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Vault-Token", c.token)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return nil, fmt.Errorf("GET %s: %w", u, err)
	}
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusServiceUnavailable:
		return nil, ErrSealed
	case http.StatusNotFound:
		return nil, ErrNotFound
	case http.StatusForbidden:
		return nil, ErrDenied
	default:
		return nil, fmt.Errorf("GET %s: %s", u, resp.Status)
	}
	var out struct {
		Data struct {
			Data map[string]any `json:"data"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("GET %s: decode: %w", u, err)
	}
	values := make(map[string]string, len(out.Data.Data))
	for k, v := range out.Data.Data {
		if s, ok := v.(string); ok {
			values[k] = s
		}
	}
	return values, nil
}
