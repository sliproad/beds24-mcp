// Command beds24-mcp is a remote MCP server that lets Claude, ChatGPT and
// other AI assistants work with a Beds24 account.
//
// It is an unofficial demo built by Slip Road and is not affiliated with
// Beds24.
//
// The program is configured with environment variables (see .env.example)
// and does one thing: serve HTTP until it is told to stop. All the logic
// lives in the packages under internal/; start reading at internal/app.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/sliproad/beds24-mcp/internal/app"
	"github.com/sliproad/beds24-mcp/internal/config"
)

// version is set when the program is built:
//
//	go build -ldflags "-X main.version=1.2.3" ./cmd/beds24-mcp
//
// The Dockerfile does this. A plain `go run` reports "dev".
var version = "dev"

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "beds24-mcp:", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		return fmt.Errorf("configuration:\n%w", err)
	}

	// Logs are JSON on standard output, one object per line. That is what
	// hosting platforms collect and search without any setup.
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: cfg.LogLevel}))

	application, err := app.New(app.Options{Config: cfg, Version: version, Logger: logger})
	if err != nil {
		return err
	}
	defer application.Close()

	server := &http.Server{
		Addr:    cfg.ListenAddr,
		Handler: application.Handler,
		// Timeouts keep a slow or stalled client from holding a connection
		// forever. The write timeout must cover the slowest tool call: a few
		// Beds24 requests of up to 20 seconds each.
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      90 * time.Second,
		IdleTimeout:       120 * time.Second,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
	}

	// ctx ends when the platform asks the program to stop. Fly.io sends
	// SIGINT; Docker and Kubernetes send SIGTERM.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Take the port first and say "listening" second, so that the log line
	// is only ever written when it is true. If the port is taken, the
	// program stops here with a message that names the address.
	listener, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		return fmt.Errorf("cannot listen on %s: %w", cfg.ListenAddr, err)
	}
	logger.Info("listening", "address", cfg.ListenAddr, "public_url", cfg.PublicURL, "mcp_endpoint", cfg.ResourceURL(), "version", version)

	go housekeeping(ctx, application)

	serverFailed := make(chan error, 1)
	go func() { serverFailed <- server.Serve(listener) }()

	select {
	case err := <-serverFailed:
		// Serve only returns on its own when something is badly wrong with
		// the listener.
		return err
	case <-ctx.Done():
	}

	// Graceful shutdown: stop accepting new requests and give the ones in
	// progress a few seconds to finish, so that a deploy does not cut off a
	// tool call halfway through.
	logger.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("shutting down: %w", err)
	}
	return nil
}

// housekeeping cleans up once at start-up and then every ten minutes until
// the program stops.
func housekeeping(ctx context.Context, application *app.App) {
	ticker := time.NewTicker(10 * time.Minute)
	defer ticker.Stop()
	for {
		application.Housekeep(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
