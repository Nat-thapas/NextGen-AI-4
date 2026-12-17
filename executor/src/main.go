package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/compress"

	"nextgen-ai-executor/executor/src/auth"
	"nextgen-ai-executor/executor/src/filecache"
	"nextgen-ai-executor/executor/src/filesource"
	"nextgen-ai-executor/executor/src/forkserver"
	"nextgen-ai-executor/executor/src/handlers/files"
	"nextgen-ai-executor/executor/src/handlers/languages"
	"nextgen-ai-executor/executor/src/handlers/python"
	"nextgen-ai-executor/executor/src/sandbox"
	"nextgen-ai-executor/executor/src/utils/env"
	"nextgen-ai-executor/executor/src/utils/logger"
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
	// running (those requests get a 503).
	signalCtx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()
	baseCtx, cancelBase := context.WithCancel(context.Background())
	defer cancelBase()

	shutdownTimeout := env.GetDurationEnvWithDefault("SHUTDOWN_TIMEOUT", 30*time.Second)

	// RESPONSE_COMPRESSION: off, or one of Fiber's compress presets.
	compression := env.GetMappedEnvWithDefault("RESPONSE_COMPRESSION", compress.LevelDisabled, map[string]compress.Level{
		"off":              compress.LevelDisabled,
		"default":          compress.LevelDefault,
		"best_speed":       compress.LevelBestSpeed,
		"best_compression": compress.LevelBestCompression,
	})

	app := fiber.New(fiber.Config{
		// Applies to /python/execute (after decoding any Content-Encoding).
		// File uploads are streamed to disk and limited by FILE_MAX_SIZE
		// instead (see handlers/files).
		BodyLimit:         int(env.GetSizeEnvWithDefault("MAX_REQUEST_BODY_SIZE", 16<<20)),
		StreamRequestBody: true,
	})

	if compression != compress.LevelDisabled {
		app.Use(compress.New(compress.Config{Level: compression}))
	}
	app.Use(auth.Middleware("/health"))

	app.Get("/health", func(c fiber.Ctx) error {
		return c.JSON(fiber.Map{
			"status":          "ok",
			"input_file_mode": python.Config.InputFileMode,
			"cgroup":          sandbox.Config.Cgroup,
			"fork_servers":    forkserver.States(),
		})
	})

	pythonHandler := python.NewHandler(baseCtx)
	pythonHandler.Register(app)
	files.Register(app)
	languages.Register(app, []languages.Language{{Name: "python", Versions: python.Config.Versions}})

	listenConfig := fiber.ListenConfig{
		GracefulContext: signalCtx,
		ShutdownTimeout: shutdownTimeout,
	}

	var address string
	if socketPath := os.Getenv("SOCKET_PATH"); socketPath != "" {
		address = socketPath
		listenConfig.ListenerNetwork = fiber.NetworkUnix
		listenConfig.UnixSocketFileMode = 0777
	} else {
		port := os.Getenv("PORT")
		if port == "" {
			port = "6173"
		}
		address = fmt.Sprintf("%s:%s", os.Getenv("HOST"), port)
		listenConfig.ListenerNetwork = fiber.NetworkTCP
	}

	err := app.Listen(address, listenConfig)

	// Listen returns once the server has shut down (or failed to start).
	// Abort anything still running and wait for its sandboxes to be cleaned up.
	cancelBase()
	pythonHandler.Wait()
	stopForkServers()

	if err != nil && signalCtx.Err() == nil {
		log.Fatalf("server stopped with error: %v\n", err)
	}
	if err != nil {
		logger.Logger.Warn("graceful shutdown timed out; in-flight executions were aborted", "error", err)
	}
	logger.Logger.Info("server stopped")
}
