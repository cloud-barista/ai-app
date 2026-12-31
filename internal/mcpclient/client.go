// Package mcpclient calls the tools of an MCP server of this prototype: the
// AI-App service, for the automation engine.
//
// The tool list and the dry-run state are read once per connection and cached:
// they change only when the AI-App service restarts, and a restart drops the
// MCP session, which is what makes the client fetch them again.
package mcpclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/rs/zerolog/log"

	"github.com/ish-hcc/ai-agent-proto/internal/mcpserver"
	"github.com/ish-hcc/ai-agent-proto/internal/redact"
	"github.com/ish-hcc/ai-agent-proto/internal/tools"
)

const (
	clientName    = "ai-mcmp-mcp-client"
	clientVersion = "0.1.0"

	// connectTimeout bounds making sure of a session, the wait for another
	// caller that is connecting included, whatever context the caller has.
	connectTimeout = 10 * time.Second
	// pingTimeout bounds asking a session whether it still answers, so that a
	// new connection gets its part of connectTimeout.
	pingTimeout = 4 * time.Second
	// readTimeout bounds one call of a read tool, so that a connection that
	// went silent is noticed. A write tool is left to the context of the
	// caller: how far it got would not be known.
	readTimeout = time.Minute
	// closeTimeout bounds telling the server that the session ended, which
	// nothing depends on.
	closeTimeout = time.Second
)

// ErrUnavailable is returned when the MCP server cannot be reached.
var ErrUnavailable = errors.New("MCP tool server is unavailable")

// DeploymentRejectedError is a confirmed validation failure before deployment admission.
type DeploymentRejectedError string

func (e DeploymentRejectedError) Error() string { return string(e) }

type namespaceKey struct{}

// WithNamespace returns a context whose MCP requests carry nsID in the
// namespace header.
func WithNamespace(ctx context.Context, nsID string) context.Context {
	return context.WithValue(ctx, namespaceKey{}, nsID)
}

// namespaceTransport sets the namespace header from the request context, so a
// single session serves calls for any namespace. It also sets the bearer token,
// when there is one, on every request.
type namespaceTransport struct {
	base  http.RoundTripper
	token string
}

func (t namespaceTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	nsID, _ := req.Context().Value(namespaceKey{}).(string)
	if nsID == "" && t.token == "" {
		return t.base.RoundTrip(req)
	}
	req = req.Clone(req.Context())
	if nsID != "" {
		req.Header.Set(mcpserver.NamespaceHeader, nsID)
	}
	if t.token != "" {
		req.Header.Set("Authorization", "Bearer "+t.token)
	}
	return t.base.RoundTrip(req)
}

// Client is a tool source backed by an MCP server of this prototype.
type Client struct {
	name       string
	endpoint   string
	display    string
	httpClient *http.Client

	// connecting is held while a connection is made. It is a channel so that
	// the wait for it ends with the context of the caller; mu is never held
	// during a network call.
	connecting chan struct{}

	mu          sync.Mutex
	session     *mcp.ClientSession
	definitions []tools.Definition
	grades      map[string]tools.Grade
	dryRun      bool
}

// New builds a Client for the Streamable HTTP endpoint. It does not connect.
// A non-empty token is sent as a bearer token.
func New(endpoint, token string) *Client {
	return NewNamed(clientName, endpoint, token)
}

// NewNamed builds a Client that introduces itself to the server as name.
func NewNamed(name, endpoint, token string) *Client {
	return &Client{
		name:       name,
		endpoint:   endpoint,
		display:    redact.URL(endpoint),
		httpClient: &http.Client{Transport: namespaceTransport{base: http.DefaultTransport, token: token}},
		connecting: make(chan struct{}, 1),
	}
}

// Endpoint reports the MCP endpoint this client talks to.
func (c *Client) Endpoint() string { return c.endpoint }

// Prepare makes sure a live session exists before a run. A session that no
// longer answers is dropped and replaced once. It returns within
// connectTimeout, or when ctx ends.
func (c *Client) Prepare(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()

	if session := c.current(); session != nil {
		pingCtx, stop := context.WithTimeout(ctx, pingTimeout)
		err := session.Ping(pingCtx, nil)
		stop()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return fmt.Errorf("%w: ping %s: %w", ErrUnavailable, c.display, ctx.Err())
		}
		log.Warn().Str("endpoint", c.display).Msg("MCP session stopped answering, reconnecting")
		c.drop(session)
	}
	return c.connect(ctx)
}

// Definitions returns the cached tool list, connecting once if there is none.
func (c *Client) Definitions() []tools.Definition {
	if c.current() == nil {
		ctx, cancel := context.WithTimeout(context.Background(), connectTimeout)
		defer cancel()
		if err := c.connect(ctx); err != nil {
			log.Warn().Err(err).Str("endpoint", c.display).Msg("Failed to read the MCP tool list")
			return nil
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.definitions
}

func (c *Client) current() *mcp.ClientSession {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.session
}

// DryRun reports the dry-run state the AI-App service announced at initialize.
func (c *Client) DryRun() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.dryRun
}

// Cached reports the tool grades and the dry-run state of the current session
// without connecting. connected is false, and grades empty, when there is no
// session.
func (c *Client) Cached() (grades map[string]tools.Grade, dryRun, connected bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	grades = make(map[string]tools.Grade, len(c.grades))
	if c.session == nil {
		return grades, false, false
	}
	for name, grade := range c.grades {
		grades[name] = grade
	}
	return grades, c.dryRun, true
}

// Grade reports the risk grade the AI-App service announced for a tool.
func (c *Client) Grade(name string) tools.Grade {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.grades[name]
}

// Call runs one tool in nsID and returns its JSON result.
//
// A failed call drops the session, unless it failed because ctx ended: other
// callers use the session too. A tool the server announced as a read is then
// called once more over a new session, and connects by itself when there is
// none. Any other tool is never called again: it may already have taken effect
// on the server. It needs a session Prepare or a read made.
func (c *Client) Call(ctx context.Context, nsID, name string, input json.RawMessage) (any, error) {
	if len(input) == 0 {
		input = json.RawMessage("{}")
	}
	read := c.Grade(name) == tools.GradeRead
	session := c.current()
	if session == nil && !read {
		return nil, fmt.Errorf("%w: not connected", ErrUnavailable)
	}

	var result *mcp.CallToolResult
	var err error
	if session != nil {
		var again bool
		if result, again, err = c.callOver(ctx, session, read, nsID, name, input); again {
			log.Warn().Str("endpoint", c.display).Str("tool", name).Str("error", err.Error()).
				Msg("MCP read failed, reconnecting to call it again")
			session = nil
		}
	}
	if session == nil {
		if session, err = c.reconnect(ctx); err != nil {
			return nil, err
		}
		result, _, err = c.callOver(ctx, session, read, nsID, name, input)
	}
	if err != nil {
		return nil, err
	}

	text := textOf(result)
	if result.IsError {
		if rejected, _ := result.Meta[mcpserver.MetaDeploymentRejected].(bool); name == "create_deployment" && rejected {
			return nil, DeploymentRejectedError(text)
		}
		return nil, errors.New(text)
	}
	return json.RawMessage(text), nil
}

// callOver makes one call over session. again says that calling once more over
// a new session is safe and may help.
func (c *Client) callOver(ctx context.Context, session *mcp.ClientSession, read bool, nsID, name string,
	input json.RawMessage) (result *mcp.CallToolResult, again bool, err error) {
	callCtx := ctx
	if read {
		var cancel context.CancelFunc
		callCtx, cancel = context.WithTimeout(ctx, readTimeout)
		defer cancel()
	}
	result, err = session.CallTool(WithNamespace(callCtx, nsID), &mcp.CallToolParams{Name: name, Arguments: input})
	if err == nil {
		return result, false, nil
	}
	if ctx.Err() == nil {
		c.drop(session)
	}
	return nil, read && callCtx.Err() == nil,
		fmt.Errorf("%w: tools/call %s: %s", ErrUnavailable, name, redact.Error(err, c.endpoint))
}

// reconnect returns the current session, made within connectTimeout when there
// is none.
func (c *Client) reconnect(ctx context.Context) (*mcp.ClientSession, error) {
	ctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	if err := c.connect(ctx); err != nil {
		return nil, err
	}
	session := c.current()
	if session == nil {
		return nil, fmt.Errorf("%w: not connected", ErrUnavailable)
	}
	return session, nil
}

// Close ends the session, if any. It returns within closeTimeout.
func (c *Client) Close() error {
	c.mu.Lock()
	session := c.session
	c.session = nil
	c.mu.Unlock()
	if session == nil {
		return nil
	}
	done := make(chan error, 1)
	go func() { done <- session.Close() }()
	select {
	case err := <-done:
		return err
	case <-time.After(closeTimeout):
		return fmt.Errorf("the MCP session did not close within %s", closeTimeout)
	}
}

// connect makes a session unless there is one. One caller connects at a time;
// the others wait for it, until ctx ends, and take the session it made.
func (c *Client) connect(ctx context.Context) error {
	late := func() error { return fmt.Errorf("%w: connect %s: %w", ErrUnavailable, c.display, ctx.Err()) }
	select {
	case c.connecting <- struct{}{}:
	case <-ctx.Done():
		return late()
	}
	// The SDK takes seconds more to give a connection up once ctx ended.
	done := make(chan error, 1)
	go func() {
		defer func() { <-c.connecting }()
		if c.current() != nil {
			done <- nil
			return
		}
		done <- c.open(ctx)
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return late()
	}
}

// open connects and keeps the session with its tool list. The caller holds
// connecting.
func (c *Client) open(ctx context.Context) error {
	transport := &mcp.StreamableClientTransport{
		Endpoint:   c.endpoint,
		HTTPClient: c.httpClient,
		// The agent only ever asks; it does not wait for server notifications.
		DisableStandaloneSSE: true,
	}
	client := mcp.NewClient(&mcp.Implementation{Name: c.name, Version: clientVersion}, nil)
	session, err := client.Connect(ctx, transport, nil)
	if err != nil {
		return fmt.Errorf("%w: connect %s: %s", ErrUnavailable, c.display, redact.Error(err, c.endpoint))
	}

	definitions := []tools.Definition{}
	grades := map[string]tools.Grade{}
	for tool, err := range session.Tools(ctx, nil) {
		if err != nil {
			_ = session.Close()
			return fmt.Errorf("%w: tools/list: %s", ErrUnavailable, redact.Error(err, c.endpoint))
		}
		definitions = append(definitions, tools.Definition{
			Name:        tool.Name,
			Description: tool.Description,
			InputSchema: tool.InputSchema,
		})
		grade, _ := tool.Meta[mcpserver.MetaGrade].(string)
		grades[tool.Name] = tools.Grade(grade)
	}

	dryRun := false
	if init := session.InitializeResult(); init != nil {
		dryRun, _ = init.Meta[mcpserver.MetaDryRun].(bool)
	}

	c.mu.Lock()
	c.session = session
	c.definitions = definitions
	c.grades = grades
	c.dryRun = dryRun
	c.mu.Unlock()

	log.Info().Str("endpoint", c.display).Int("tools", len(definitions)).Bool("dryRun", dryRun).
		Msg("Connected to the MCP server")
	return nil
}

// drop forgets session, unless another one replaced it. Closing it waits for
// the calls of others that are still in progress on it, so nobody waits for
// that.
func (c *Client) drop(session *mcp.ClientSession) {
	c.mu.Lock()
	if c.session == session {
		c.session = nil
	}
	c.mu.Unlock()
	go func() { _ = session.Close() }()
}

// textOf joins the text contents of a tool result. The AI-App server returns
// exactly one.
func textOf(result *mcp.CallToolResult) string {
	parts := make([]string, 0, len(result.Content))
	for _, content := range result.Content {
		if text, ok := content.(*mcp.TextContent); ok {
			parts = append(parts, text.Text)
		}
	}
	return strings.Join(parts, "\n")
}
