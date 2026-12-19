// Package config loads the configuration from environment variables
// (12-factor). No sensitive value has a default.
package config

import (
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/caarlos0/env/v11"
)

// Config is the complete application configuration.
type Config struct {
	Env      string   `env:"APP_ENV" envDefault:"development"`
	HTTP     HTTP     `envPrefix:"HTTP_"`
	Database Database `envPrefix:"DATABASE_"`
	Auth     Auth     `envPrefix:"AUTH_"`
	Log      Log      `envPrefix:"LOG_"`
}

// HTTP groups the HTTP server settings.
type HTTP struct {
	Addr              string        `env:"ADDR"                envDefault:":8080"`
	ReadHeaderTimeout time.Duration `env:"READ_HEADER_TIMEOUT" envDefault:"5s"`
	ReadTimeout       time.Duration `env:"READ_TIMEOUT"        envDefault:"10s"`
	WriteTimeout      time.Duration `env:"WRITE_TIMEOUT"       envDefault:"15s"`
	IdleTimeout       time.Duration `env:"IDLE_TIMEOUT"        envDefault:"60s"`
	ShutdownTimeout   time.Duration `env:"SHUTDOWN_TIMEOUT"    envDefault:"20s"`
	MaxBodyBytes      int64         `env:"MAX_BODY_BYTES"      envDefault:"1048576"`
	// Origins allowed for the frontend (CORS), comma-separated.
	// Empty = CORS disabled (frontend served on the same origin).
	CORSAllowedOrigins []string `env:"CORS_ALLOWED_ORIGINS" envSeparator:","`
}

// Database groups the PostgreSQL settings.
type Database struct {
	// e.g. postgres://user:pass@host:5432/db?sslmode=disable
	URL             string        `env:"URL,required,notEmpty,unset"`
	MaxConns        int32         `env:"MAX_CONNS"          envDefault:"10"`
	MinConns        int32         `env:"MIN_CONNS"          envDefault:"0"`
	MaxConnLifetime time.Duration `env:"MAX_CONN_LIFETIME"  envDefault:"1h"`
	MaxConnIdleTime time.Duration `env:"MAX_CONN_IDLE_TIME" envDefault:"30m"`
	ConnectTimeout  time.Duration `env:"CONNECT_TIMEOUT"    envDefault:"5s"`
}

// Auth groups the OIDC and session settings.
type Auth struct {
	// IdP URL, e.g. https://auth.example.com
	Issuer       string `env:"ISSUER,required,notEmpty"`
	ClientID     string `env:"CLIENT_ID,required,notEmpty"`
	ClientSecret string `env:"CLIENT_SECRET,required,notEmpty,unset"`
	// Public URL of /auth/callback, registered identically at the IdP.
	RedirectURL string   `env:"REDIRECT_URL,required,notEmpty"`
	Scopes      []string `env:"SCOPES" envSeparator:" " envDefault:"openid profile email offline_access"`
	// Base64-encoded 32-byte keys for the short-lived OIDC cookies.
	// Generate with: openssl rand -base64 32
	CookieHashKey    string `env:"COOKIE_HASH_KEY,required,notEmpty,unset"`
	CookieEncryptKey string `env:"COOKIE_ENCRYPT_KEY,required,notEmpty,unset"`
	// Base64-encoded 32-byte key encrypting sessions at rest in PostgreSQL.
	// Changing it invalidates every open session.
	SessionEncryptKey string `env:"SESSION_ENCRYPT_KEY,required,notEmpty,unset"`
	// false only for local development without HTTPS.
	SecureCookies bool          `env:"SECURE_COOKIES" envDefault:"true"`
	SessionTTL    time.Duration `env:"SESSION_TTL"    envDefault:"8h"`
	// Frontend pages after login and logout (the latter registered at the IdP).
	PostLoginURL  string `env:"POST_LOGIN_URL,required,notEmpty"`
	PostLogoutURL string `env:"POST_LOGOUT_URL,required,notEmpty"`
}

// CookieKeys decodes the base64 cookie keys.
func (a Auth) CookieKeys() (hashKey, encryptKey []byte, err error) {
	hashKey, err = decodeKey(a.CookieHashKey)
	if err != nil {
		return nil, nil, fmt.Errorf("AUTH_COOKIE_HASH_KEY %w", err)
	}
	encryptKey, err = decodeKey(a.CookieEncryptKey)
	if err != nil {
		return nil, nil, fmt.Errorf("AUTH_COOKIE_ENCRYPT_KEY %w", err)
	}
	return hashKey, encryptKey, nil
}

// SessionKey decodes the base64 session encryption key.
func (a Auth) SessionKey() ([]byte, error) {
	key, err := decodeKey(a.SessionEncryptKey)
	if err != nil {
		return nil, fmt.Errorf("AUTH_SESSION_ENCRYPT_KEY %w", err)
	}
	return key, nil
}

func decodeKey(s string) ([]byte, error) {
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil, errors.New("must be base64-encoded")
	}
	if len(b) != 32 {
		return nil, fmt.Errorf("must decode to 32 bytes, got %d", len(b))
	}
	return b, nil
}

// Log groups the logging settings.
type Log struct {
	Level  slog.Level `env:"LEVEL"  envDefault:"info"`
	Format string     `env:"FORMAT" envDefault:"json"` // json | text
}

// Load reads and validates the configuration.
func Load() (Config, error) {
	cfg, err := env.ParseAs[Config]()
	if err != nil {
		return Config{}, fmt.Errorf("config: %w", err)
	}
	if err := cfg.validate(); err != nil {
		return Config{}, fmt.Errorf("config: %w", err)
	}
	return cfg, nil
}

func (c Config) validate() error {
	var errs []error
	if c.Log.Format != "json" && c.Log.Format != "text" {
		errs = append(errs, fmt.Errorf("LOG_FORMAT must be json or text, got %q", c.Log.Format))
	}
	if c.Database.MinConns > c.Database.MaxConns {
		errs = append(errs, errors.New("DATABASE_MIN_CONNS must be <= DATABASE_MAX_CONNS"))
	}
	if c.HTTP.MaxBodyBytes <= 0 {
		errs = append(errs, errors.New("HTTP_MAX_BODY_BYTES must be > 0"))
	}
	if _, _, err := c.Auth.CookieKeys(); err != nil {
		errs = append(errs, err)
	}
	if _, err := c.Auth.SessionKey(); err != nil {
		errs = append(errs, err)
	}
	if c.Auth.SessionTTL <= 0 {
		errs = append(errs, errors.New("AUTH_SESSION_TTL must be > 0"))
	}
	return errors.Join(errs...)
}
