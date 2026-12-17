package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"api/internal/app"
	"api/internal/config"
	"api/internal/platform/logger"

	"github.com/joho/godotenv"
)

// devEnv is the APP_ENV value of local development, the only environment
// that reads a .env file. Other environments get their variables from the
// platform (CI/CD, orchestrator, secret manager).
const devEnv = "development"

func main() {
	if err := run(); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "fatal:", err)
		os.Exit(1)
	}
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := loadDotEnv(); err != nil {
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

// loadDotEnv reads .env in development only. APP_ENV comes from the real
// environment, never from the file: an unset APP_ENV means development,
// like the default in config. A missing .env is not an error, and variables
// already set in the environment always take precedence over the file.
func loadDotEnv() error {
	if env := os.Getenv("APP_ENV"); env != "" && env != devEnv {
		return nil
	}
	if err := godotenv.Load(); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("load .env: %w", err)
	}
	return nil
}
