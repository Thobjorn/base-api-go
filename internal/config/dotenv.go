package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/joho/godotenv"
)

// LoadDotEnv reads .env in development only. Other environments get their
// variables from the platform (CI/CD, orchestrator, secret manager).
//
// APP_ENV comes from the real environment, never from the file: an unset
// APP_ENV means development, like the default in Config. A missing .env is
// not an error, and variables already set in the environment always take
// precedence over the file.
func LoadDotEnv() error {
	if env := os.Getenv("APP_ENV"); env != "" && env != EnvDevelopment {
		return nil
	}
	if err := godotenv.Load(); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("load .env: %w", err)
	}
	return nil
}
