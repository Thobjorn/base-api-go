package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"api/internal/app"
	"api/internal/config"
	"api/internal/platform/logger"

	"github.com/joho/godotenv"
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

	if err := godotenv.Load(); err != nil {
		return err
	}

	cfg, err := config.Load()
	if err != nil {
		return err
	}

	log := logger.New(os.Stdout, cfg.Log.Level, cfg.Log.Format).
		With(slog.String("service", "api"), slog.String("env", cfg.Env))
	slog.SetDefault(log)

	a, err := app.New(ctx, cfg, log)

	if err != nil {
		return err
	}

	return a.Run(ctx)
}
