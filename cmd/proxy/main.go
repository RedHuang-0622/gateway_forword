// Package main provides the reverse proxy command-line entrypoint.
package main

import (
	"context"
	"flag"
	"io"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"go-http-forward/internal/config"
	"go-http-forward/internal/logging"
	"go-http-forward/internal/proxy/http"
	"go-http-forward/internal/proxy/pipe"
)

// main loads configuration, starts the proxy, and handles graceful shutdown.
func main() {
	configPath := flag.String("config", "", "JSON config file")
	flag.Parse()

	cfg, err := config.LoadFile(*configPath)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	cfg, err = config.ApplyFlags(cfg, flag.Args())
	if err != nil {
		log.Fatalf("apply flags: %v", err)
	}

	logger, closeLog := buildLogger(cfg.Logging)
	defer closeLog()

	p := pipe.NewPipeline(cfg, logger)
	svc, err := http.NewService(cfg, p, logger)
	if err != nil {
		logger.Printf("new service: %v", err)
		p.Close()
		return
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- svc.Start()
	}()

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	select {
	case sig := <-sigCh:
		logger.Printf("received signal=%s, shutting down", sig)
	case err := <-errCh:
		if err != nil {
			logger.Printf("serve: %v", err)
		}
	}

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()

	if err := svc.Shutdown(shutdownCtx); err != nil {
		logger.Printf("graceful shutdown failed: %v", err)
		_ = svc.Close()
	}
}

func buildLogger(cfg config.LoggingConfig) (*log.Logger, func()) {
	if cfg.Directory != "" {
		factory := logging.NewFactory(cfg.Directory)
		logger, _, err := factory.Logger("gateway")
		if err != nil {
			log.Fatalf("open log factory: %v", err)
		}
		return logger, func() { _ = factory.Close() }
	}
	if cfg.File == "" {
		return log.New(os.Stdout, "", log.LstdFlags), func() {}
	}
	file, err := os.OpenFile(cfg.File, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		log.Fatalf("open log: %v", err)
	}
	return log.New(io.MultiWriter(os.Stdout, file), "", log.LstdFlags), func() { _ = file.Close() }
}
