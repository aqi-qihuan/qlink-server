package config

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

const shutdownTimeout = 10 * time.Second

// NewHTTPServer builds a time-bounded HTTP server.
// gin's r.Run() leaves every HTTP timeout at zero, letting slow or stuck
// clients hold connections and goroutines indefinitely.
func NewHTTPServer(port string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              ":" + port,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
}

// RunHTTPServer serves until SIGINT/SIGTERM (or parent cancellation), runs
// the supplied cleanups (e.g. registry/scheduler Stop) and drains in-flight
// requests. http.ErrServerClosed is treated as a normal shutdown.
func RunHTTPServer(parent context.Context, srv *http.Server, cleanups ...func()) error {
	ctx, stop := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	defer stop()

	go func() {
		<-ctx.Done()
		for _, cleanup := range cleanups {
			if cleanup != nil {
				cleanup()
			}
		}
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			log.Printf("[HTTP] graceful shutdown failed: %v", err)
		}
	}()

	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
