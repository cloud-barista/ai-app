// Package rest wires the Echo HTTP server and its routes.
package rest

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/labstack/echo/v4/middleware"
	echoSwagger "github.com/swaggo/echo-swagger"

	_ "github.com/ish-hcc/ai-agent-proto/api/docs"

	"github.com/ish-hcc/ai-agent-proto/internal/appstore"
	"github.com/ish-hcc/ai-agent-proto/internal/archive"
	"github.com/ish-hcc/ai-agent-proto/internal/catalogsync"
	"github.com/ish-hcc/ai-agent-proto/internal/config"
	"github.com/ish-hcc/ai-agent-proto/internal/engine"
	"github.com/ish-hcc/ai-agent-proto/internal/mcpserver"
	"github.com/ish-hcc/ai-agent-proto/internal/modelcat"
	"github.com/ish-hcc/ai-agent-proto/internal/nodedeploy"
	"github.com/ish-hcc/ai-agent-proto/internal/recommend"
	"github.com/ish-hcc/ai-agent-proto/internal/semaphore"
	"github.com/ish-hcc/ai-agent-proto/internal/tools"
	"github.com/ish-hcc/ai-agent-proto/internal/tumblebug"
)

// BasePath is the mount point for every route of this service.
const BasePath = "/aiapp"

const approvedDeploymentPath = "/engine/automation/mcp"
const approvedSubmissionPath = "/mcp/approval"

const (
	// readHeaderTimeout bounds how long a connection may take to send the
	// headers of a request.
	readHeaderTimeout = 10 * time.Second
	// idleTimeout closes a connection kept open between requests. It is longer
	// than the 90 seconds a Go client keeps one, so the client closes first.
	idleTimeout = 2 * time.Minute
)

// Server owns the Echo instance and its lifecycle.
type Server struct {
	echo *echo.Echo
	port int
}

// AppDependencies are the service layer objects the AI-App routes are built on.
type AppDependencies struct {
	Archive *archive.Store
	Tools   *tools.Registry
	// Models is the AI model catalog.
	Models *modelcat.Store
	// Apps is the store of uploaded AI applications.
	Apps *appstore.Store
	// NodeDeploy deploys models and applications onto existing nodes.
	NodeDeploy *nodedeploy.Service
	// Recommend answers model and application recommendation requests. Nil
	// leaves both unconfigured, so a valid request is answered with 501.
	Recommend *recommend.Service
	// Status checks Semaphore, CB-Tumblebug and the stage folder. Nil builds
	// one from the configuration with clients of its own.
	Status *StatusChecker
	// Sync fills the model catalog from public model sources. Nil leaves the
	// catalog sync disabled: GET /catalog/sync says so and POST answers 503.
	Sync *catalogsync.Runner
	// Secrets keeps the credentials of the catalog sources. Nil leaves them
	// unavailable: the credential routes answer 503.
	Secrets SecretStore
	// KeyStoreFailed says Secrets is nil because the OpenBao key store could
	// not be opened, and not because no OpenBao is configured.
	KeyStoreFailed bool
}

// NewAppServer builds the AI-App service: catalog, deployment, tools, the MCP
// server, the console, and proxies to the automation engine and to the partner
// natural language agent.
func NewAppServer(cfg *config.Config, deps AppDependencies) *Server {
	recommender := deps.Recommend
	if recommender == nil {
		recommender, _ = recommend.Open("", "", recommend.NewCatalog(deps.Models, deps.Apps))
	}
	status := deps.Status
	if status == nil {
		status = NewStatusChecker(cfg, semaphore.NewClient(cfg.Semaphore), tumblebug.NewClient(cfg.Tumblebug))
	}
	handler := &Handler{
		archive: deps.Archive,
		tools:   deps.Tools,
		models:  deps.Models,
		apps:    deps.Apps,

		nodeDeploy: deps.NodeDeploy,
		recommend:  recommender,
		status:     status,
		sync:       deps.Sync,
		secrets:    deps.Secrets,

		keyStoreFailed: deps.KeyStoreFailed,
	}

	// The engine and partner agent readiness are open here as their own are
	// there: the console overview asks for them before anyone has entered a
	// token.
	open := []string{partnerNLPrefix + "/readyz", enginePrefix + "/readyz"}
	if cfg.Engine.ApprovalToken != "" {
		open = append(open, BasePath+approvedDeploymentPath)
		if deps.NodeDeploy != nil {
			open = append(open, BasePath+approvedSubmissionPath)
		}
	}
	e := newEcho(cfg, open...)
	g := e.Group(BasePath)
	g.GET("/readyz", RestGetReadyz)
	g.GET("/status", handler.RestGetStatus)
	g.GET("/api/*", echoSwagger.WrapHandler)

	// The operator console, served from this origin so that it can call the
	// routes below without a CORS policy. The page itself is open and sends the
	// bearer token the operator enters on every call it makes.
	g.GET("/ui", RestGetConsole)

	// AI applications: uploaded files and the script a node runs, by name and
	// version.
	g.POST("/apps", handler.RestPostAppBundle)
	g.GET("/apps", handler.RestGetAllAppBundles)
	g.GET("/apps/:name", handler.RestGetAppBundle)
	g.GET("/apps/:name/versions/:version", handler.RestGetAppBundleVersion)
	g.DELETE("/apps/:name", handler.RestDeleteAppBundle)

	// AI model catalog: models, the artifacts each is published as, and the
	// inference runtime profiles those artifacts run on.
	g.GET("/models", handler.RestGetAllModels)
	g.POST("/models", handler.RestPostModel)
	g.GET("/catalog/sync", handler.RestGetCatalogSync)
	g.POST("/catalog/sync", handler.RestPostCatalogSync)
	g.GET("/models/:modelId", handler.RestGetModel)
	g.DELETE("/models/:modelId", handler.RestDeleteModel)
	g.GET("/models/:modelId/artifacts/:artifactId/compose", handler.RestGetModelCompose)
	g.GET("/runtimes", handler.RestGetAllRuntimeProfiles)
	g.GET("/runtimes/:runtimeId", handler.RestGetRuntimeProfile)

	// The credentials the catalog sync reads its sources with.
	g.PUT("/credentials/dockerhub", handler.RestPutDockerHubCredential)
	g.GET("/credentials/dockerhub", handler.RestGetDockerHubCredential)
	g.DELETE("/credentials/dockerhub", handler.RestDeleteDockerHubCredential)

	// Deployment of inference services and applications onto nodes CB-Tumblebug
	// already runs, and control of those nodes.
	g.POST("/deployments", handler.RestPostNodeDeployment)
	g.GET("/deployments", handler.RestGetAllNodeDeployments)
	g.GET("/deployments/:id", handler.RestGetNodeDeployment)
	g.DELETE("/deployments/:id", handler.RestDeleteNodeDeployment)
	g.GET("/deployments/:id/logs", handler.RestGetNodeDeploymentLogs)
	g.GET("/deployments/:id/progress", handler.RestGetNodeDeploymentProgress)
	g.POST("/deployments/:id/control", handler.RestPostNodeDeploymentControl)

	// What serves on the nodes now, derived from the deployment records.
	g.GET("/endpoints", handler.RestGetAllEndpoints)

	// Recommendation of models and applications for a requirement. No
	// recommender is built in; see internal/recommend.
	rg := g.Group("/recommendations")
	rg.POST("/models", handler.RestPostModelRecommendation)
	rg.POST("/apps", handler.RestPostAppRecommendation)

	// The tool surface the agent works through.
	g.GET("/tools", handler.RestGetTools)

	// The same tools as an MCP server over Streamable HTTP.
	g.Any("/mcp", echo.WrapHandler(mcpserver.NewHandler(deps.Tools)))
	if token := cfg.Engine.ApprovalToken; token != "" && deps.NodeDeploy != nil {
		approved := tools.NewApprovedNodeDeployRegistry(deps.NodeDeploy)
		g.Any(approvedSubmissionPath, echo.WrapHandler(mcpserver.NewHandler(approved)), RequireBearer(token))
	}

	// The automation engine runs in its own process. The console and operators
	// keep one address, so its routes are forwarded from here with their path,
	// MCP endpoint included.
	engineProxy := echo.WrapHandler(newEngineProxy(cfg.Engine.URL))
	g.Any("/engine/*", engineProxy)
	if token := cfg.Engine.ApprovalToken; token != "" {
		g.Any(approvedDeploymentPath, engineProxy, RequireBearer(token))
	}

	// Natural language instructions are the partner institution's area. Its
	// agent, here a mock, is reached the same way, path unchanged.
	g.Any("/partner/nl/*", echo.WrapHandler(newPartnerNLProxy(cfg.PartnerNL.URL)))

	// Infrastructure recommendation is the partner institution's area too.
	// AI-App does not call it; the console reaches it here, under one origin.
	g.Any("/partner/rec/*", echo.WrapHandler(newPartnerRecProxy(cfg.PartnerRec.URL)))

	// Deploy and control archive.
	g.GET("/archive", handler.RestGetArchive)
	g.GET("/archive/:runId", handler.RestGetArchiveRun)

	return &Server{echo: e, port: cfg.Server.Port}
}

// EngineDependencies are the service layer objects the engine routes are built on.
type EngineDependencies struct {
	Engine *engine.Engine
	Card   *engine.CardBuilder
	// Tools are the workflows as MCP tools.
	Tools *tools.Registry
	// ApprovedDeploymentTools are restricted to the AI-Ops approval service.
	ApprovedDeploymentTools *tools.Registry
}

// NewEngineServer builds the automation engine service: workflows over REST and
// MCP, the engine run archive and the engine card.
func NewEngineServer(cfg *config.Config, deps EngineDependencies) *Server {
	handler := &Handler{
		engine:     deps.Engine,
		engineCard: deps.Card,
	}

	// The engine readiness is also served under the engine prefix, the path the
	// AI-App service forwards unchanged.
	token := cfg.Engine.ApprovalToken
	open := []string{enginePrefix + "/readyz"}
	approvedEnabled := token != "" && deps.ApprovedDeploymentTools != nil
	if approvedEnabled {
		open = append(open, BasePath+approvedDeploymentPath)
	}
	e := newEcho(cfg, open...)
	g := e.Group(BasePath)
	g.GET("/readyz", RestGetReadyz)
	g.GET("/engine/readyz", RestGetReadyz)

	g.POST("/engine/workflows/:workflow", handler.RestPostEngineWorkflow)
	g.GET("/engine/runs", handler.RestGetEngineRuns)
	g.GET("/engine/runs/:runId", handler.RestGetEngineRun)
	g.GET("/engine/card", handler.RestGetEngineCard)

	// The workflows as MCP tools over Streamable HTTP. The namespace comes from
	// the namespace header, as on the AI-App MCP server.
	g.Any("/engine/mcp", echo.WrapHandler(mcpserver.NewNamedHandler(engine.MCPServerName, deps.Tools)))
	if approvedEnabled {
		g.Any(approvedDeploymentPath, echo.WrapHandler(mcpserver.NewNamedHandler(engine.ApprovedDeploymentServerName,
			deps.ApprovedDeploymentTools)), RequireBearer(token))
	}

	return &Server{echo: e, port: cfg.Engine.Port}
}

// newEcho builds an Echo instance that refuses requests other sites make
// through a browser, see GuardBrowser, requires the configured token on every
// route but the open ones, see RequireBearer, and bounds request bodies, see
// LimitBody. It has no read or write timeout: an upload, an MCP stream and a
// workflow that waits for its deployment all take as long as they take.
func newEcho(cfg *config.Config, extraOpen ...string) *echo.Echo {
	e := echo.New()
	e.HideBanner = true
	e.HidePort = true
	e.Server.ReadHeaderTimeout = readHeaderTimeout
	e.Server.IdleTimeout = idleTimeout
	e.Use(middleware.Recover())
	e.Use(middleware.RequestID())
	e.Use(GuardBrowser(cfg.Auth.Token, cfg.Server.AllowedHosts, enginePrefix+"/readyz", partnerNLPrefix+"/readyz"))
	e.Use(RequireBearer(cfg.Auth.Token, extraOpen...))
	e.Use(LimitBody)
	return e
}

// Start blocks serving HTTP until the server is shut down.
func (s *Server) Start() error {
	if err := s.echo.Start(fmt.Sprintf(":%d", s.port)); err != nil && err != http.ErrServerClosed {
		return fmt.Errorf("http server stopped: %w", err)
	}
	return nil
}

// Shutdown gracefully stops the server.
func (s *Server) Shutdown(ctx context.Context) error {
	if err := s.echo.Shutdown(ctx); err != nil {
		return fmt.Errorf("failed to shut down http server: %w", err)
	}
	return nil
}

// Port reports the port the server listens on.
func (s *Server) Port() int {
	return s.port
}
