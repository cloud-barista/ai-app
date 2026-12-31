// Command ai-app-server serves the AI-App service: the AI model catalog, the
// registered AI applications, deployment of both onto nodes CB-Tumblebug already
// runs, the tools as an MCP server, the operator console and the deploy and
// control archive.
//
// The automation engine runs as cmd/ai-automation-engine and reaches the tools
// over MCP. Natural language instructions are the partner institution's area;
// its agent, a mock under mock/partner/nlagent until the real one exists, calls
// the engine. Both are forwarded from here so that the console keeps one
// address.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/ish-hcc/ai-agent-proto/internal/appstore"
	"github.com/ish-hcc/ai-agent-proto/internal/archive"
	"github.com/ish-hcc/ai-agent-proto/internal/catalogsync"
	"github.com/ish-hcc/ai-agent-proto/internal/catalogsync/sources"
	"github.com/ish-hcc/ai-agent-proto/internal/config"
	"github.com/ish-hcc/ai-agent-proto/internal/modelcat"
	"github.com/ish-hcc/ai-agent-proto/internal/nodedeploy"
	"github.com/ish-hcc/ai-agent-proto/internal/openbao"
	"github.com/ish-hcc/ai-agent-proto/internal/recommend"
	"github.com/ish-hcc/ai-agent-proto/internal/rest"
	"github.com/ish-hcc/ai-agent-proto/internal/semaphore"
	"github.com/ish-hcc/ai-agent-proto/internal/tools"
	"github.com/ish-hcc/ai-agent-proto/internal/tumblebug"
)

const shutdownTimeout = 10 * time.Second

// openBaoStartupWait bounds how long the first catalog sync waits for OpenBao.
const openBaoStartupWait = 30 * time.Second

// openBaoShutdownWait bounds the wait at shutdown for an OpenBao call in
// progress. An initialization comes after a status call of up to 10 seconds
// and may itself take 30, and it must get to save the unseal key it is given
// before the key store is closed.
const openBaoShutdownWait = 45 * time.Second

// nodeDeployShutdownTimeout bounds the wait for running node deployments at
// shutdown. Each stops its Semaphore task and deletes the SSH key it
// registered, which takes up to a minute when Semaphore does not answer.
const nodeDeployShutdownTimeout = 70 * time.Second

// @title AI-MCMP AI-App Service (Prototype)
// @version 0.1.0
// @description Keeps an AI model catalog (models, the artifacts each is published as, and the inference runtime profiles they run on), registers AI applications as a name, files and a script with versions, deploys an inference service or an application onto nodes CB-Tumblebug already runs through Semaphore, publishes the same capabilities as MCP tools and archives every deploy and control call. Automation engine routes and the partner natural language agent routes are forwarded to their own processes.
// @description With authentication off, a request is answered only under an IP address, localhost, a name without a dot or a name in AIAPP_ALLOWED_HOSTS, and gets 403 otherwise. A write request from a web page of another site gets 403 with or without authentication. A request body over 4 MiB gets 413, except on POST /apps, which has a bound of its own.
// @license.name Apache 2.0
// @license.url http://www.apache.org/licenses/LICENSE-2.0.html
// @BasePath /aiapp
// @securityDefinitions.apikey BearerAuth
// @in header
// @name Authorization
// @description "Bearer <token>". Required on every route but readiness, the console and this documentation when AIAPP_AUTH_TOKEN is set.
func main() {
	ctx := context.Background()

	// The settings file is optional. Every setting has a default, so a checkout
	// with no file starts and serves everything that does not touch a cloud.
	if err := config.LoadEnvFile(config.DefaultEnvFile); err != nil {
		log.Error().Err(err).Str("file", config.DefaultEnvFile).Msg("Failed to read the settings file")
		os.Exit(1)
	}

	cfg, err := config.Load()
	if err != nil {
		log.Error().Err(err).Msg("Failed to load configuration")
		os.Exit(1)
	}

	archiveStore, err := archive.NewStore(cfg.Archive.Dir)
	if err != nil {
		log.Error().Err(err).Msg("Failed to open archive")
		os.Exit(1)
	}

	modelCatalog, loaded, err := modelcat.Open(cfg.Model.StoreFile)
	if err != nil {
		log.Error().Err(err).Msg("Failed to open AI model catalog")
		os.Exit(1)
	}
	if !loaded {
		if err := modelcat.Seed(ctx, modelCatalog); err != nil {
			log.Error().Err(err).Msg("Failed to seed AI model catalog")
			os.Exit(1)
		}
	}
	if cfg.Model.StoreFile == "" {
		log.Warn().Msg("AIAPP_MODEL_STORE_FILE is not set: the AI model catalog is kept in memory and registered models are lost on restart")
	}

	syncCtx, stopSync := context.WithCancel(ctx)
	defer stopSync()

	// The OpenBao that keeps the credentials of the catalog sources. AI-App
	// runs without it: the sources are then read anonymously.
	var bao *openbao.Client
	keyStoreFailed := false
	if cfg.OpenBao.Addr == "" {
		log.Info().Msg("AIAPP_VAULT_ADDR is not set: no credentials can be registered, and catalog sync reads Docker Hub anonymously, which stops at 100 repositories")
	} else if keys, err := openbao.OpenKeyStore(cfg.OpenBao.KeyDir); err != nil {
		log.Error().Err(err).Str("dir", cfg.OpenBao.KeyDir).
			Msg("Failed to open the OpenBao key store (AIAPP_VAULT_KEY_DIR): OpenBao is left unused")
		keyStoreFailed = true
	} else {
		defer keys.Close()
		bao = openbao.New(cfg.OpenBao.Addr, keys)
		log.Info().Str("openbao", cfg.OpenBao.Addr).Str("keyDir", cfg.OpenBao.KeyDir).
			Msg("AI-App initializes and unseals its OpenBao itself")
	}
	var syncRunner *catalogsync.Runner
	if cfg.CatalogSync.Enabled {
		var sourceOptions []sources.Option
		if bao != nil {
			sourceOptions = append(sourceOptions, sources.WithDockerHubCredentials(
				func(ctx context.Context) (string, string, error) {
					secret, err := bao.ReadKV(ctx, openbao.DockerHubPath)
					if errors.Is(err, openbao.ErrNotFound) {
						return "", "", fmt.Errorf("%w (PUT /aiapp/credentials/dockerhub)", sources.ErrNoDockerHubAccount)
					}
					if err != nil {
						return "", "", err
					}
					return secret.Values["username"], secret.Values["token"], nil
				}))
		} else if keyStoreFailed {
			sourceOptions = append(sourceOptions, sources.WithDockerHubCredentials(
				func(context.Context) (string, string, error) {
					return "", "", errors.New("the OpenBao key store could not be opened")
				}))
		}
		syncSources, err := sources.New(cfg.CatalogSync.Sources, sourceOptions...)
		if err != nil {
			log.Error().Err(err).Msg("Failed to set up catalog sync sources")
			os.Exit(1)
		}
		syncRunner = catalogsync.NewRunner(modelCatalog, syncSources,
			catalogsync.Options{Limit: cfg.CatalogSync.Limit}, cfg.CatalogSync.Interval)
		log.Info().Strs("sources", cfg.CatalogSync.Sources).Str("interval", cfg.CatalogSync.Interval.String()).
			Int("limit", cfg.CatalogSync.Limit).Msg("Catalog sync is on")
	} else {
		log.Info().Msg("AIAPP_CATALOG_SYNC_ENABLED is off: the model catalog is not filled from public sources")
	}

	appStore, err := appstore.Open(cfg.AppStore.Dir, cfg.AppStore.UploadMaxBytes)
	if err != nil {
		log.Error().Err(err).Msg("Failed to open AI application store")
		os.Exit(1)
	}

	tumblebugClient := tumblebug.NewClient(cfg.Tumblebug)

	deploymentStore, err := nodedeploy.OpenStore(cfg.NodeDeploy.StoreFile)
	if err != nil {
		log.Error().Err(err).Msg("Failed to open node deployment records")
		os.Exit(1)
	}
	if cfg.NodeDeploy.StoreFile == "" {
		log.Warn().Msg("AIAPP_DEPLOYMENT_STORE_FILE is not set: node deployment records are kept in memory and lost on restart")
	}
	semaphoreClient := semaphore.NewClient(cfg.Semaphore)
	nodeDeployService := nodedeploy.NewService(tumblebugClient, semaphoreClient,
		modelCatalog, appStore, deploymentStore, archiveStore, nodedeploy.Options{
			StageRoot:     cfg.Stage.Root,
			SpecNamespace: cfg.Tumblebug.SpecNamespace,
			DryRun:        cfg.Tumblebug.DryRun,
			OpenPorts:     cfg.NodeDeploy.OpenPorts,
		})
	if cfg.Semaphore.URL == "" {
		log.Warn().Msg("AIAPP_SEMAPHORE_URL is not set: deployments onto nodes fail when they reach Semaphore, unless dry run is on")
	}
	if cfg.Semaphore.UIURL == "" {
		log.Info().Msg("AIAPP_SEMAPHORE_UI_URL is not set: deployment records carry no links to their Semaphore tasks")
	}

	recommender, err := recommend.Open(cfg.Recommender.Model, cfg.Recommender.App,
		recommend.NewCatalog(modelCatalog, appStore))
	if err != nil {
		log.Error().Err(err).Msg("Failed to set up recommenders")
		os.Exit(1)
	}
	if cfg.Recommender.Model == "" || cfg.Recommender.App == "" {
		log.Info().Str("model", cfg.Recommender.Model).Str("app", cfg.Recommender.App).
			Msg("A recommender is not configured: its recommendation route answers 501")
	}

	registry := tools.NewRegistry(cfg.Tumblebug.DryRun)
	tools.RegisterModels(registry, modelCatalog)
	tools.RegisterApps(registry, appStore)
	tools.RegisterNodeDeploy(registry, nodeDeployService)

	// Which CB-Tumblebug this talks to is worth one line at startup whatever the
	// answer, because a service pointed at the wrong platform behaves normally
	// until the first deployment and then fails somewhere far from the cause.
	if cfg.Tumblebug.BaseURLFromDefault {
		log.Warn().Str("url", cfg.Tumblebug.BaseURL).Str("source", "default").
			Msg("CB-Tumblebug base URL was not configured, so deployment calls will not reach a real platform")
	} else {
		log.Info().Str("url", cfg.Tumblebug.BaseURL).Str("source", "environment").
			Msg("Using CB-Tumblebug")
	}
	if cfg.Tumblebug.DryRun {
		log.Warn().Msg("Dry run is on: node deployments place their files and stop before Semaphore, and node control calls are blocked")
	}
	if cfg.Auth.Token == "" {
		log.Warn().Msg("AIAPP_AUTH_TOKEN is not set: authentication is off and every route is open")
	}

	// A nil *openbao.Client in the interface would not be a nil interface.
	var secrets rest.SecretStore
	if bao != nil {
		secrets = bao
	}
	server := rest.NewAppServer(cfg, rest.AppDependencies{
		Archive: archiveStore,
		Tools:   registry,
		Models:  modelCatalog,
		Apps:    appStore,

		NodeDeploy: nodeDeployService,
		Recommend:  recommender,
		Status:     rest.NewStatusChecker(cfg, semaphoreClient, tumblebugClient),
		Sync:       syncRunner,
		Secrets:    secrets,

		KeyStoreFailed: keyStoreFailed,
	})
	rest.MarkReady()
	// OpenBao is brought up at the start, and for as long as it takes.
	waitForOpenBao := func(ctx context.Context) {
		first, cancel := context.WithTimeout(ctx, openBaoStartupWait)
		ready := bao.WaitReady(first)
		cancel()
		if !ready {
			go bao.WaitReady(ctx)
		}
	}
	switch {
	case bao == nil:
		if syncRunner != nil {
			syncRunner.Start(syncCtx)
		}
	case syncRunner == nil:
		go waitForOpenBao(syncCtx)
	default:
		// The first run of the sync waits a moment for OpenBao: a run that
		// starts before it is unsealed lists Docker Hub anonymously, and
		// what that leaves out is missing until the next run.
		syncRunner.SetBeforeFirstRun(waitForOpenBao)
		syncRunner.Start(syncCtx)
	}

	go func() {
		log.Info().Int("port", server.Port()).Str("basePath", rest.BasePath).
			Int("tools", len(registry.Names())).Str("engineUrl", cfg.Engine.URL).Str("partnerNlUrl", cfg.PartnerNL.URL).
			Str("partnerRecUrl", cfg.PartnerRec.URL).Msg("Starting server")
		if err := server.Start(); err != nil {
			log.Error().Err(err).Msg("Server stopped unexpectedly")
			// As at shutdown: an initialization in progress gets to save
			// its unseal key.
			if bao != nil && !bao.Close(openBaoShutdownWait) {
				log.Error().Msg("An OpenBao call was still in progress at exit")
			}
			os.Exit(1)
		}
	}()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	<-sig
	stopSync()
	// Beside the rest of the shutdown, which is given longer than this.
	baoClosed := make(chan bool, 1)
	go func() { baoClosed <- bao == nil || bao.Close(openBaoShutdownWait) }()

	// Node deployments are shut down beside the HTTP server and whether or not
	// it stops cleanly: each deletes the SSH key it registered in Semaphore,
	// and an open request must not take from the time for that.
	serverErr, deployErr := shutdown(server.Shutdown, nodeDeployService.Shutdown, shutdownTimeout, nodeDeployShutdownTimeout)
	if !<-baoClosed {
		log.Error().Msg("An OpenBao call was still in progress at shutdown")
	}
	if serverErr != nil {
		log.Error().Err(serverErr).Msg("Graceful shutdown failed")
	}
	if deployErr != nil {
		log.Error().Err(deployErr).Msg("Node deployments did not finish cleaning up")
	}
	if serverErr != nil || deployErr != nil {
		os.Exit(1)
	}
	log.Info().Msg("Server stopped")
}

// shutdown stops the HTTP server and the node deployments at once, each within
// its own time. The deployments are waited for again after the server, for one
// a last request started.
func shutdown(server, deployments func(context.Context) error, serverTime, deployTime time.Duration) (serverErr, deployErr error) {
	deployCtx, cancelDeploy := context.WithTimeout(context.Background(), deployTime)
	defer cancelDeploy()
	done := make(chan error, 1)
	go func() { done <- deployments(deployCtx) }()

	serverCtx, cancel := context.WithTimeout(context.Background(), serverTime)
	defer cancel()
	serverErr = server(serverCtx)
	if deployErr = <-done; deployErr == nil {
		deployErr = deployments(deployCtx)
	}
	return serverErr, deployErr
}
