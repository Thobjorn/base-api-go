// Package config loads the configuration from environment variables
// (12-factor). No sensitive value has a default.
package config

import (
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"net/url"
	"reflect"
	"regexp"
	"strings"
	"time"

	"github.com/caarlos0/env/v11"
)

// EnvDevelopment is the APP_ENV value of local development, the only
// environment where plain HTTP and insecure cookies are allowed.
const EnvDevelopment = "development"

// serviceName also is a word of a topic: no dot, which separates words, nor
// * and #, which match several of them.
var serviceName = regexp.MustCompile(`^[a-z0-9-]{1,50}$`)

// Config is the complete configuration of the API.
type Config struct {
	// ServiceName identifies this service in the logs, the audit trail and
	// the broker: two services of a project never share it.
	ServiceName string `env:"SERVICE_NAME" envDefault:"api"`
	// development, staging, production or dev-<name>. Every value but
	// development gets the production rules.
	Env       string    `env:"APP_ENV" envDefault:"development"`
	HTTP      HTTP      `envPrefix:"HTTP_"`
	Database  Database  `envPrefix:"DATABASE_"`
	Auth      Auth      `envPrefix:"AUTH_"`
	Audit     Audit     `envPrefix:"AUDIT_"`
	Messaging Messaging `envPrefix:"MESSAGING_"`
	Log       Log       `envPrefix:"LOG_"`
}

// Messaging groups the message broker (RabbitMQ) settings.
type Messaging struct {
	// URL of the broker, amqps://user:password@host:5671/vhost (amqp://
	// allowed in development). Empty = no broker: the outbox relay does not
	// run. Removed from the environment once read.
	URL string `env:"URL,unset"`
	// Exchange is the topic exchange messages are published to.
	Exchange string `env:"EXCHANGE" envDefault:"events"`
}

// Enabled reports whether a broker is configured.
func (m Messaging) Enabled() bool { return m.URL != "" }

// Audit groups the audit trail settings.
type Audit struct {
	// Enabled records audit events (auth.login, auth.logout...) for the
	// immutable audit trail. Off by default: it needs a message broker and
	// object storage.
	Enabled bool `env:"ENABLED" envDefault:"false"`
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
	// * = any origin, development only.
	CORSAllowedOrigins []string `env:"CORS_ALLOWED_ORIGINS" envSeparator:","`
	// Proxies (ingress, load balancer) allowed to give the client address
	// through X-Forwarded-For, comma-separated networks or addresses.
	// Empty = the header is ignored, the connection address is the client.
	TrustedProxiesRaw []string `env:"TRUSTED_PROXIES" envSeparator:","`
}

// TrustedProxies returns the trusted proxies as networks (an address is a
// single-address network). Invalid entries are refused by Load.
func (h HTTP) TrustedProxies() []netip.Prefix {
	prefixes := make([]netip.Prefix, 0, len(h.TrustedProxiesRaw))
	for _, raw := range h.TrustedProxiesRaw {
		if p, err := parseProxy(raw); err == nil {
			prefixes = append(prefixes, p)
		}
	}
	return prefixes
}

func parseProxy(raw string) (netip.Prefix, error) {
	raw = strings.TrimSpace(raw)
	if strings.Contains(raw, "/") {
		p, err := netip.ParsePrefix(raw)
		return p.Masked(), err
	}
	ip, err := netip.ParseAddr(raw)
	if err != nil {
		return netip.Prefix{}, err
	}
	return netip.PrefixFrom(ip, ip.BitLen()), nil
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

func (l Log) check() error {
	if l.Format != "json" && l.Format != "text" {
		return fmt.Errorf("LOG_FORMAT must be json or text, got %q", l.Format)
	}
	return nil
}

// Load reads and validates the configuration of the API.
func Load() (Config, error) {
	cfg, err := env.ParseAs[Config]()
	if err != nil {
		return Config{}, fmt.Errorf("config: %w", nameVariables(err, reflect.TypeFor[Config]()))
	}
	if err := cfg.validate(); err != nil {
		return Config{}, fmt.Errorf("config: %w", err)
	}
	return cfg, nil
}

// IsDevelopment reports whether the production rules are relaxed.
func (c Config) IsDevelopment() bool { return c.Env == EnvDevelopment }

// nameVariables rewrites the errors of parsing t by the env library, which
// name the Go field (ReadTimeout), so that they name the variable to fix
// (HTTP_READ_TIMEOUT). The other errors already name it.
func nameVariables(err error, t reflect.Type) error {
	var agg env.AggregateError
	if !errors.As(err, &agg) {
		return err
	}
	keys := envKeys(t, "")
	errs := make([]error, 0, len(agg.Errors))
	for _, e := range agg.Errors {
		var pe env.ParseError
		if errors.As(e, &pe) && keys[pe.Name] != "" {
			e = fmt.Errorf("%s: invalid value: %w", keys[pe.Name], pe.Err)
		}
		errs = append(errs, e)
	}
	return errors.Join(errs...)
}

// envKeys maps the Go field names of t to their environment variables. A
// field name used twice maps to "" (ambiguous): its error is left as is.
func envKeys(t reflect.Type, prefix string) map[string]string {
	keys := map[string]string{}
	for i := range t.NumField() {
		f := t.Field(i)
		if p, ok := f.Tag.Lookup("envPrefix"); ok && f.Type.Kind() == reflect.Struct {
			for name, key := range envKeys(f.Type, prefix+p) {
				addKey(keys, name, key)
			}
			continue
		}
		if name, _, _ := strings.Cut(f.Tag.Get("env"), ","); name != "" {
			addKey(keys, f.Name, prefix+name)
		}
	}
	return keys
}

func addKey(keys map[string]string, field, key string) {
	if _, dup := keys[field]; dup {
		keys[field] = ""
		return
	}
	keys[field] = key
}

func (c Config) validate() error {
	var errs []error
	if !serviceName.MatchString(c.ServiceName) {
		errs = append(errs, fmt.Errorf("SERVICE_NAME must be 1 to 50 lowercase letters, digits or hyphens, got %q", c.ServiceName))
	}
	if err := c.Log.check(); err != nil {
		errs = append(errs, err)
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
	if !c.IsDevelopment() && !c.Auth.SecureCookies {
		errs = append(errs, fmt.Errorf("AUTH_SECURE_COOKIES can only be false when APP_ENV=%s", EnvDevelopment))
	}
	for _, u := range []struct{ name, value string }{
		{"AUTH_ISSUER", c.Auth.Issuer},
		{"AUTH_REDIRECT_URL", c.Auth.RedirectURL},
		{"AUTH_POST_LOGIN_URL", c.Auth.PostLoginURL},
		{"AUTH_POST_LOGOUT_URL", c.Auth.PostLogoutURL},
	} {
		if err := c.checkURL(u.value); err != nil {
			errs = append(errs, fmt.Errorf("%s %w", u.name, err))
		}
	}
	errs = append(errs, c.Auth.distinctKeys()...)
	errs = append(errs, c.messagingErrors()...)
	for _, raw := range c.HTTP.TrustedProxiesRaw {
		if _, err := parseProxy(raw); err != nil {
			errs = append(errs, fmt.Errorf("HTTP_TRUSTED_PROXIES must contain networks or addresses like 10.0.0.0/8, got %q", raw))
		}
	}
	for _, o := range c.HTTP.CORSAllowedOrigins {
		if err := c.checkOrigin(o); err != nil {
			errs = append(errs, fmt.Errorf("HTTP_CORS_ALLOWED_ORIGINS %w", err))
		}
	}
	return errors.Join(errs...)
}

// checkURL requires an absolute http(s) URL, with https outside development.
func (c Config) checkURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return fmt.Errorf("must be an absolute https URL, got %q", raw)
	}
	if u.Scheme != "https" && !c.IsDevelopment() {
		return fmt.Errorf("must use https outside APP_ENV=%s, got %q", EnvDevelopment, raw)
	}
	return nil
}

// messagingErrors checks the broker settings and the services needing it.
func (c Config) messagingErrors() []error {
	var errs []error
	if c.Audit.Enabled && !c.Messaging.Enabled() {
		errs = append(errs, errors.New("AUDIT_ENABLED requires MESSAGING_URL: audit events are delivered through the message broker"))
	}
	if c.Messaging.Enabled() {
		if err := c.checkBrokerURL(c.Messaging.URL); err != nil {
			errs = append(errs, fmt.Errorf("MESSAGING_URL %w", err))
		}
	}
	return errs
}

// checkBrokerURL requires an amqps:// URL with a host, amqp:// being allowed
// in development. The URL holds a password: it never appears in errors.
func (c Config) checkBrokerURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Hostname() == "" || (u.Scheme != "amqps" && u.Scheme != "amqp") {
		return errors.New("must be a broker URL like amqps://user:password@host:5671/vhost")
	}
	if u.Scheme != "amqps" && !c.IsDevelopment() {
		return fmt.Errorf("must use amqps (TLS) outside APP_ENV=%s", EnvDevelopment)
	}
	return nil
}

// checkOrigin requires an origin exactly as browsers send it:
// scheme://host[:port], nothing else, and https outside development.
// In development, "*" allows any origin (e.g. a frontend on a random port).
func (c Config) checkOrigin(raw string) error {
	if raw == "*" {
		if c.IsDevelopment() {
			return nil
		}
		return fmt.Errorf("can only contain * when APP_ENV=%s", EnvDevelopment)
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" ||
		u.Fragment != "" || strings.Contains(u.Host, "*") || u.String() != raw ||
		(u.Scheme != "https" && u.Scheme != "http") {
		return fmt.Errorf("must contain exact origins like https://app.example.com, got %q", raw)
	}
	if u.Scheme != "https" && !c.IsDevelopment() {
		return fmt.Errorf("must use https outside APP_ENV=%s, got %q", EnvDevelopment, raw)
	}
	return nil
}

// distinctKeys reports keys reused for another purpose: one leaked key must
// not compromise the other mechanisms. Values are never included.
func (a Auth) distinctKeys() []error {
	keys := []struct{ name, value string }{
		{"AUTH_COOKIE_HASH_KEY", a.CookieHashKey},
		{"AUTH_COOKIE_ENCRYPT_KEY", a.CookieEncryptKey},
		{"AUTH_SESSION_ENCRYPT_KEY", a.SessionEncryptKey},
	}
	var errs []error
	for i := range keys {
		for j := i + 1; j < len(keys); j++ {
			if keys[i].value != "" && keys[i].value == keys[j].value {
				errs = append(errs, fmt.Errorf("%s and %s must be different keys", keys[i].name, keys[j].name))
			}
		}
	}
	return errs
}
