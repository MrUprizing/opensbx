package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"sync"
	"time"

	"opensbx/internal/api"
	"opensbx/internal/applecontainer"
	"opensbx/internal/cli"
	"opensbx/internal/config"
	"opensbx/internal/database"
	"opensbx/internal/docker"
	"opensbx/internal/firecracker"
	"opensbx/internal/images"
	"opensbx/internal/localauth"
	"opensbx/internal/logging"
	"opensbx/internal/processctl"
	"opensbx/internal/proxy"
	"opensbx/internal/runtimechoice"
	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"
	"opensbx/internal/service"
	"opensbx/internal/terminaltext"

	"github.com/gin-gonic/gin"
	"github.com/gofrs/flock"
	"github.com/mattn/go-isatty"
	swaggerfiles "github.com/swaggo/files"
	ginSwagger "github.com/swaggo/gin-swagger"

	_ "opensbx/docs"
)

// @title           Opensbx API
// @version         1.0
// @description     Lightweight sandbox API for running untrusted code in isolated environments.
// @host      localhost:18089
// @BasePath  /v1

// @securityDefinitions.apikey  ApiKeyAuth
// @in                          header
// @name                        Authorization
// @description                 Enter "Bearer {your-api-key}"

func main() {
	if err := runCLI(os.Args[1:], os.Stdout); err != nil {
		var exit *cli.ExitError
		if errors.As(err, &exit) {
			os.Exit(exit.Code)
		}
		fmt.Fprintf(os.Stderr, "opensbx: %s\n", terminaltext.Escape(err.Error(), false))
		os.Exit(1)
	}
}

func runServer(cfg *config.Config) (result error) {
	logFileCloser, err := logging.Setup(cfg.LogFile)
	if err != nil {
		return fmt.Errorf("logging setup failed: %w", err)
	}
	defer logFileCloser.Close()
	// Background launches have no stderr. Keep the actual startup failure as
	// the last log entry, even when initialization fails before binding.
	defer func() {
		if result != nil {
			log.Printf("server failed: %s", terminaltext.Escape(result.Error(), false))
		}
	}()

	ctx, stop := signal.NotifyContext(context.Background(), serverSignals()...)
	defer stop()
	choice, err := runtimechoice.Select(ctx, cfg.Runtime, runtime.GOOS, isatty.IsTerminal(os.Stdin.Fd()), os.Stdin, os.Stdout)
	if err != nil {
		return fmt.Errorf("runtime selection failed: %w", err)
	}
	dbPath, err := cfg.ExecutionPath(choice)
	if err != nil {
		return fmt.Errorf("local state: %w", err)
	}
	executionLock := flock.New(dbPath + ".lock")
	locked, err := executionLock.TryLock()
	if err != nil {
		return fmt.Errorf("could not lock execution database: %w", err)
	}
	if !locked {
		return errors.New("execution database already in use by another OpenSBX process; stop that server before starting another")
	}
	defer executionLock.Unlock()
	serverLock, err := processctl.Acquire(cfg.DataDir)
	if err != nil {
		return err
	}
	defer serverLock.Close()
	key := cfg.APIKey
	if key == "" {
		key, err = localauth.EnsureKey(cfg.DataDir)
		if err != nil {
			return fmt.Errorf("management authentication: %w", err)
		}
	}
	var appleRunner applecontainer.Runner
	if choice == "container" {
		checkCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		appleRunner, err = applecontainer.Resolve(checkCtx)
		cancel()
		if err != nil {
			return fmt.Errorf("runtime validation failed: %w", err)
		}
	}
	db, err := database.Open(dbPath)
	if err != nil {
		return err
	}
	pool, err := db.DB()
	if err != nil {
		return err
	}
	defer pool.Close()
	repo := database.NewRepository(db)
	var dc runtimeio.Backend
	checkCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	switch choice {
	case "container":
		// service.New probes Capabilities, including CLI/service compatibility.
		dc = applecontainer.New(repo, appleRunner, nil)
	case "firecracker":
		dc, err = firecracker.New(checkCtx, repo, cfg.DataDir)
	case "docker":
		dc, err = docker.NewWithIsolation(checkCtx, repo, cfg.Isolation)
	}
	cancel()
	if err != nil {
		return fmt.Errorf("runtime validation failed: %w", err)
	}
	log.Printf("sandbox runtime: %s (database: %s)", choice, dbPath)

	store, err := images.Open(cfg.DataDir)
	if err != nil {
		return fmt.Errorf("image store: %w", err)
	}
	adapter := runtimeio.New(dc, dc, repo)
	app, err := service.New(ctx, adapter, adapter, store, repo)
	if err != nil {
		return fmt.Errorf("application setup: %w", err)
	}
	if err := app.OpenSnapshots(ctx, dbPath+".snapshots", cfg.SnapshotBudgetMiB<<20); err != nil {
		return fmt.Errorf("snapshot recovery: %w", err)
	}
	proxyServer := proxy.New(app.Route)
	// Recovery is intentionally not a constructor side effect. Runtime validation,
	// process/database locks and image-store initialization have all succeeded.
	err = dc.Recover(ctx)
	if err != nil {
		return fmt.Errorf("sandbox recovery incomplete (durable intents retained; restore runtime/database access and restart): %w", err)
	}
	volumeDriver, _ := dc.(sandbox.VolumeDriver)
	if err := app.RecoverVolumes(ctx, volumeDriver); err != nil {
		return fmt.Errorf("volume recovery: %w", err)
	}
	if err := app.RequireProfile(ctx, cfg.MinimumProfile); err != nil {
		return fmt.Errorf("minimum isolation profile: %w", err)
	}
	if choice == "docker" {
		caps, _ := app.DoctorCapabilities()
		log.Printf("Docker isolation: %s", caps.Isolation)
	}
	// Open one loopback listener only after runtime and store validation.
	listener, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return fmt.Errorf("api listen: %w", listenError(cfg.Addr, err))
	}
	defer listener.Close()
	unbind := func() {}
	if cfg.APIKey == "" {
		release, err := localauth.Bind(cfg.DataDir, listener.Addr().(*net.TCPAddr).AddrPort())
		if err != nil {
			return fmt.Errorf("management endpoint: %w", err)
		}
		unbind = sync.OnceFunc(release)
		defer unbind()
	}
	app.SetAddress(listener.Addr())
	stopWarming, err := app.StartWarming(ctx, cfg.Prewarm)
	if err != nil {
		return fmt.Errorf("prewarm setup: %w", err)
	}
	// History replay can start native resources before readiness is published.
	// Drain them on startup errors as well as on a normal shutdown.
	stopSnapshots := app.StartSnapshots(ctx)
	stopWarnings := app.StartExpiryWarnings(ctx)
	defer func() {
		stopWarnings()
		stopSnapshots()
		stopWarming()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		dc.Shutdown(shutdownCtx)
		log.Println("server stopped")
	}()
	proxyHandler := proxyServer.Handler()

	log.Printf("logs file: %s", cfg.LogFile)

	// --- API server ---
	r := gin.New()
	r.Use(logging.RequestLogger(), gin.Recovery())

	v1 := r.Group("/v1", api.APIKeyAuth(key))

	h := api.New(app)
	h.RegisterHealthCheck(r)
	h.RegisterRoutes(v1)
	mcpHandler := api.NewMCPHandler(app)
	mcp := v1.Group("")
	mcp.Use(api.MCPMetadataLogger())
	mcp.Any("/mcp", gin.WrapH(mcpHandler))
	mcp.Any("/mcp/*path", gin.WrapH(mcpHandler))

	r.GET("/swagger/*any", ginSwagger.WrapHandler(swaggerfiles.Handler))

	r.NoRoute(func(c *gin.Context) {
		c.JSON(http.StatusNotFound, gin.H{
			"code":    "NOT_FOUND",
			"message": "route not found",
		})
	})

	// Graceful shutdown on terminal or process-control signals stops tracked containers.
	srv := &http.Server{Addr: listener.Addr().String(), Handler: proxy.LocalHandler(listener.Addr(), r, proxyHandler), ReadHeaderTimeout: 10 * time.Second}
	return serveAPI(ctx, listener, srv, serverLock, unbind, h)
}

func serveAPI(ctx context.Context, listener net.Listener, srv *http.Server, serverLock *processctl.ServerLock, unbind func(), h *api.Handler) error {
	serveErrors := make(chan error, 1)
	go func() {
		log.Printf("local API and sandbox URLs listening on %s", listener.Addr())
		if err := srv.Serve(listener); err != nil && err != http.ErrServerClosed {
			serveErrors <- err
		}
	}()
	readyCtx, cancelReady := context.WithTimeout(ctx, 5*time.Second)
	if err := waitForAPIReady(readyCtx, listener.Addr().String()); err != nil {
		cancelReady()
		return err
	}
	cancelReady()
	log.Printf("OpenSBX ready (PID %d): %s", os.Getpid(), listener.Addr())
	if err := serverLock.Publish(os.Getpid()); err != nil {
		return fmt.Errorf("record server process: %w", err)
	}

	select {
	case <-ctx.Done():
	case err := <-serveErrors:
		return fmt.Errorf("api server stopped unexpectedly: %w", err)
	}
	log.Println("shutting down: stopping incoming traffic...")
	unbind()

	httpShutdownCtx, cancelHTTP := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelHTTP()
	h.ShutdownTerminals(httpShutdownCtx)
	shutdownHTTP(httpShutdownCtx, srv)

	log.Println("shutting down: stopping tracked sandboxes...")
	return nil
}

func shutdownHTTP(ctx context.Context, srv *http.Server) {
	if err := srv.Shutdown(ctx); err != nil {
		_ = srv.Close()
		if errors.Is(err, context.DeadlineExceeded) {
			log.Printf("api shutdown: timeout reached")
		} else {
			log.Printf("api shutdown: %v", err)
		}
	}
}

func listenError(addr string, err error) error {
	if isAddressInUse(err) {
		return fmt.Errorf("address %s is already in use; choose another loopback port with --addr 127.0.0.1:18090", addr)
	}
	return fmt.Errorf("cannot listen on %s: %w", addr, err)
}

func waitForAPIReady(ctx context.Context, addr string) error {
	client := &http.Client{Timeout: 500 * time.Millisecond}
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/swagger/index.html", nil)
		if err != nil {
			return fmt.Errorf("prepare API readiness check: %w", err)
		}
		response, requestErr := client.Do(req)
		if response != nil {
			_ = response.Body.Close()
			if requestErr == nil && response.StatusCode == http.StatusOK {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("API did not become ready: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}
