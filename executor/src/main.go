package main

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"nextgen-ai-executor/executor/src/auth"
	"nextgen-ai-executor/executor/src/filecache"
	"nextgen-ai-executor/executor/src/filesource"
	"nextgen-ai-executor/executor/src/forkserver"
	"nextgen-ai-executor/executor/src/handlers/files"
	"nextgen-ai-executor/executor/src/handlers/languages"
	"nextgen-ai-executor/executor/src/handlers/python"
	"nextgen-ai-executor/executor/src/sandbox"
	"nextgen-ai-executor/executor/src/utils/compression"
	"nextgen-ai-executor/executor/src/utils/env"
	"nextgen-ai-executor/executor/src/utils/logger"
	"nextgen-ai-executor/executor/src/utils/response"
)

func main() {
	if err := sandbox.Init(); err != nil {
		log.Fatalf("failed to initialize sandbox: %v\n", err)
	}
	if err := filecache.Init(); err != nil {
		log.Fatalf("failed to initialize file cache: %v\n", err)
	}
	if err := filesource.Init(); err != nil {
		log.Fatalf("invalid file source configuration: %v\n", err)
	}
	if err := auth.Init(); err != nil {
		log.Fatalf("invalid authentication configuration: %v\n", err)
	}
	logger.Logger.Info("authentication", "enabled", auth.Config.Enabled)
	if err := python.CheckInputFileMounts(context.Background()); err != nil {
		log.Fatalf("input file check failed: %v\n", err)
	}
	logger.Logger.Info("input files", "mode", python.Config.InputFileMode)

	// Stopped (with the processes) when main returns.
	forkServerCtx, stopForkServers := context.WithCancel(context.Background())
	defer stopForkServers()
	if err := python.StartForkServers(forkServerCtx); err != nil {
		log.Fatalf("failed to start fork servers: %v\n", err)
	}

	// signalCtx is cancelled on SIGINT/SIGTERM and starts a graceful shutdown:
	// stop accepting connections and wait up to SHUTDOWN_TIMEOUT for in-flight
	// requests. baseCtx is cancelled after that to abort whatever is still
	// running (those requests get a 503). Every request's context derives
	// from baseCtx, and is also cancelled when its client goes away.
	signalCtx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()
	baseCtx, cancelBase := context.WithCancel(context.Background())
	defer cancelBase()

	shutdownTimeout := env.GetDurationEnvWithDefault("SHUTDOWN_TIMEOUT", 30*time.Second)
	response.Compression = env.GetMappedEnvWithDefault("RESPONSE_COMPRESSION", compression.Off, compression.Levels)
	// Applies to /python/execute, as sent and decoded. File uploads are
	// streamed to disk and limited by FILE_MAX_SIZE instead (see handlers/files).
	maxBodySize := env.GetSizeEnvWithDefault("MAX_REQUEST_BODY_SIZE", 16<<20)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		response.JSON(w, r, http.StatusOK, map[string]any{
			"status":          "ok",
			"input_file_mode": python.Config.InputFileMode,
			"fork_servers":    forkserver.States(),
		})
	})
	pythonHandler := python.NewHandler(baseCtx, maxBodySize)
	pythonHandler.Register(mux)
	files.Register(mux)
	languages.Register(mux, []languages.Language{{Name: "python", Versions: python.Config.Versions}})

	listener, err := listen()
	if err != nil {
		log.Fatalf("failed to listen: %v\n", err)
	}
	logger.Logger.Info("listening", "address", listener.Addr().String())

	server := &http.Server{
		Handler:     auth.Middleware(mux, "/health"),
		BaseContext: func(net.Listener) context.Context { return baseCtx },
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- server.Serve(listener) }()

	var shutdownErr error
	select {
	case err = <-serveErr:
	case <-signalCtx.Done():
		ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		shutdownErr = server.Shutdown(ctx)
		cancel()
	}

	// Abort anything still running, let those requests send their 503 and wait
	// for their sandboxes to be cleaned up.
	cancelBase()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	_ = server.Shutdown(ctx)
	cancel()
	pythonHandler.Wait()
	_ = server.Close()
	stopForkServers()

	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("server stopped with error: %v\n", err)
	}
	if shutdownErr != nil {
		logger.Logger.Warn("graceful shutdown timed out; in-flight executions were aborted", "error", shutdownErr)
	}
	logger.Logger.Info("server stopped")
}

// listen opens the Unix socket SOCKET_PATH, or if that is empty, the TCP
// address HOST:PORT.
func listen() (net.Listener, error) {
	if socketPath := os.Getenv("SOCKET_PATH"); socketPath != "" {
		// Remove a socket left behind by a previous run.
		if err := os.Remove(socketPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		listener, err := net.Listen("unix", socketPath)
		if err != nil {
			return nil, err
		}
		if err := os.Chmod(socketPath, 0777); err != nil {
			listener.Close()
			return nil, err
		}
		return listener, nil
	}
	port := os.Getenv("PORT")
	if port == "" {
		port = "6173"
	}
	return net.Listen("tcp", net.JoinHostPort(os.Getenv("HOST"), port))
}
