// Command audit-listener writes the audit events published by the API to an
// immutable bucket. It is deployed next to the API when AUDIT_ENABLED=true.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"api/internal/auditlistener"
	"api/internal/config"
	"api/internal/platform/logger"
)

func main() {
	if err := run(); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "fatal:", err)
		os.Exit(1)
	}
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := config.LoadDotEnv(); err != nil {
		return err
	}

	cfg, err := config.LoadAuditListener()
	if err != nil {
		return err
	}

	log := logger.New(os.Stdout, cfg.Log.Level, cfg.Log.Format).
		With(slog.String("service", "audit-listener"), slog.String("env", cfg.Env))
	slog.SetDefault(log)

	return auditlistener.New(cfg, log).Run(ctx)
}
