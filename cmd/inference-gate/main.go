package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"inference-gate/internal/gate"
)

func main() {
	if err := run(); err != nil {
		log.Print(err)
		os.Exit(1)
	}
}

func run() error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	listen := flag.String("listen", "127.0.0.1:11435", "HTTP listen address (localhost by default)")
	backend := flag.String("backend", "http://127.0.0.1:11434", "single backend HTTP(S) origin")
	state := flag.String("state", filepath.Join(home, ".gamestatus"), "local Linux game state cache file")
	poll := flag.Duration("poll", 2*time.Second, "state file polling interval")
	restore := flag.Duration("restore-delay", 30*time.Second, "continuous fresh inactivity required before admission")
	shutdown := flag.Duration("shutdown-timeout", 30*time.Second, "maximum time to drain streams on process shutdown")
	flag.Parse()
	if flag.NArg() != 0 {
		return fmt.Errorf("unexpected positional arguments")
	}
	if *shutdown <= 0 {
		return fmt.Errorf("shutdown-timeout must be positive")
	}
	logger := log.New(os.Stderr, "inference-gate: ", log.LstdFlags)
	g, err := gate.New(gate.Config{Backend: *backend, StatePath: *state, PollInterval: *poll, RestoreDelay: *restore, Logger: logger})
	if err != nil {
		return err
	}
	defer g.CloseIdleConnections()
	listener, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	defer listener.Close()
	srv := newStreamingHTTPServer(g, logger)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	watchDone := make(chan struct{})
	go func() { defer close(watchDone); g.Watch(ctx) }()
	serveDone := make(chan error, 1)
	go func() { serveDone <- srv.Serve(listener) }()
	logger.Printf("listening on http://%s backend=%s", listener.Addr(), *backend)
	select {
	case err = <-serveDone:
		stop()
		<-watchDone
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	case <-ctx.Done():
		g.BeginShutdown()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), *shutdown)
		defer cancel()
		err = srv.Shutdown(shutdownCtx)
		if err != nil {
			_ = srv.Close()
			logger.Printf("shutdown drain failed; connections closed: %v", err)
		}
		<-watchDone
		<-serveDone
		return err
	}
}

func newStreamingHTTPServer(g *gate.Gate, logger *log.Logger) *http.Server {
	return &http.Server{
		Handler:           g,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 20,
		ErrorLog:          logger,
	}
}
