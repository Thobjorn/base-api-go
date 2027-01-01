package config_test

import (
	"crypto/rand"
	"encoding/base64"
	"log/slog"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"api/internal/config"
)

// configPrefixes are the prefixes of every variable read by config.Load.
var configPrefixes = []string{"APP_", "HTTP_", "DATABASE_", "AUTH_", "LOG_", "AUDIT_", "MESSAGING_"}

// secrets are the variables holding a secret.
var secrets = []string{
	"DATABASE_URL",
	"MESSAGING_URL",
	"AUTH_CLIENT_SECRET",
	"AUTH_COOKIE_HASH_KEY",
	"AUTH_COOKIE_ENCRYPT_KEY",
	"AUTH_SESSION_ENCRYPT_KEY",
}

// required are the variables without default.
var required = []string{
	"DATABASE_URL",
	"AUTH_ISSUER",
	"AUTH_CLIENT_ID",
	"AUTH_CLIENT_SECRET",
	"AUTH_REDIRECT_URL",
	"AUTH_COOKIE_HASH_KEY",
	"AUTH_COOKIE_ENCRYPT_KEY",
	"AUTH_SESSION_ENCRYPT_KEY",
	"AUTH_POST_LOGIN_URL",
	"AUTH_POST_LOGOUT_URL",
}

// production sets the minimal environment of a production deployment: the
// required variables only, every other setting left to its default. Any
// variable already set in the shell running the tests is cleared first.
func production(t *testing.T) {
	t.Helper()
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if slices.ContainsFunc(configPrefixes, func(p string) bool { return strings.HasPrefix(name, p) }) {
			unset(t, name)
		}
	}
	vars := map[string]string{
		"APP_ENV":                  "production",
		"DATABASE_URL":             "postgres://api:db-password@db.internal:5432/api?sslmode=verify-full",
		"AUTH_ISSUER":              "https://auth.example.com",
		"AUTH_CLIENT_ID":           "api-client",
		"AUTH_CLIENT_SECRET":       "client-secret-value",
		"AUTH_REDIRECT_URL":        "https://api.example.com/auth/callback",
		"AUTH_COOKIE_HASH_KEY":     newKey(t),
		"AUTH_COOKIE_ENCRYPT_KEY":  newKey(t),
		"AUTH_SESSION_ENCRYPT_KEY": newKey(t),
		"AUTH_POST_LOGIN_URL":      "https://app.example.com/",
		"AUTH_POST_LOGOUT_URL":     "https://app.example.com/goodbye",
		"MESSAGING_URL":            "amqps://api:broker-password@broker.internal:5671/api",
	}
	for name, value := range vars {
		t.Setenv(name, value)
	}
}

// unset removes a variable for the duration of the test.
func unset(t *testing.T, name string) {
	t.Helper()
	t.Setenv(name, "") // restores the original value after the test
	if err := os.Unsetenv(name); err != nil {
		t.Fatal(err)
	}
}

func newKey(t *testing.T) string {
	t.Helper()
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(b)
}

func mustLoad(t *testing.T) config.Config {
	t.Helper()
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	return cfg
}

// mustFail loads the configuration, checks the error names every given
// variable, so that the operator knows what to fix, and returns its message.
func mustFail(t *testing.T, names ...string) string {
	t.Helper()
	_, err := config.Load()
	if err == nil {
		t.Fatalf("Load succeeded, want an error about %v", names)
	}
	for _, name := range names {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("error %q does not name %s", err, name)
		}
	}
	return err.Error()
}

func TestProductionDeploymentLoadsWithSecureDefaults(t *testing.T) {
	production(t)

	cfg := mustLoad(t)

	if !cfg.Auth.SecureCookies {
		t.Error("cookies are not secure by default")
	}
	if cfg.Auth.SessionTTL != 8*time.Hour {
		t.Errorf("session TTL = %v, want 8h", cfg.Auth.SessionTTL)
	}
	if !slices.Contains(cfg.Auth.Scopes, "openid") {
		t.Errorf("scopes = %v, want openid among them", cfg.Auth.Scopes)
	}
	if cfg.Log.Format != "json" || cfg.Log.Level != slog.LevelInfo {
		t.Errorf("log = %s/%v, want json/info", cfg.Log.Format, cfg.Log.Level)
	}
	if len(cfg.HTTP.CORSAllowedOrigins) != 0 {
		t.Errorf("CORS origins = %v, want none by default", cfg.HTTP.CORSAllowedOrigins)
	}
	for name, d := range map[string]time.Duration{
		"read header": cfg.HTTP.ReadHeaderTimeout,
		"read":        cfg.HTTP.ReadTimeout,
		"write":       cfg.HTTP.WriteTimeout,
		"idle":        cfg.HTTP.IdleTimeout,
	} {
		if d <= 0 {
			t.Errorf("HTTP %s timeout = %v, want a bound", name, d)
		}
	}
}

func TestEmptyValuesFallBackToDefaults(t *testing.T) {
	production(t)
	// A copied .env.example leaves optional settings empty.
	t.Setenv("AUTH_SECURE_COOKIES", "")
	t.Setenv("AUTH_SESSION_TTL", "")
	t.Setenv("LOG_FORMAT", "")

	cfg := mustLoad(t)

	if !cfg.Auth.SecureCookies || cfg.Auth.SessionTTL != 8*time.Hour || cfg.Log.Format != "json" {
		t.Errorf("empty values did not fall back to defaults: %+v %+v", cfg.Auth, cfg.Log)
	}
}

func TestEveryRequiredVariableMustBeSet(t *testing.T) {
	for _, name := range required {
		t.Run(name+" missing", func(t *testing.T) {
			production(t)
			unset(t, name)
			mustFail(t, name)
		})
		t.Run(name+" empty", func(t *testing.T) {
			production(t)
			t.Setenv(name, "")
			mustFail(t, name)
		})
	}
}

func TestSecretsAreRemovedFromTheEnvironmentOnceLoaded(t *testing.T) {
	production(t)

	cfg := mustLoad(t)

	// Child processes, crash reports and environment dumps must not see them.
	for _, name := range secrets {
		if _, set := os.LookupEnv(name); set {
			t.Errorf("%s is still in the environment", name)
		}
	}
	if cfg.Auth.ClientSecret != "client-secret-value" {
		t.Error("the client secret was lost while removing it from the environment")
	}
}

func TestInvalidKeysAreRejectedWithoutRevealingThem(t *testing.T) {
	keys := []string{"AUTH_COOKIE_HASH_KEY", "AUTH_COOKIE_ENCRYPT_KEY", "AUTH_SESSION_ENCRYPT_KEY"}
	values := map[string]string{
		"not base64":   "this-is-a-secret-but-not-base64!",
		"16 bytes":     base64.StdEncoding.EncodeToString([]byte("sixteen-byte-key")),
		"64 bytes":     base64.StdEncoding.EncodeToString(make([]byte, 64)),
		"raw 32 chars": "0123456789abcdef0123456789abcdef",
	}
	for _, name := range keys {
		for label, value := range values {
			t.Run(name+" "+label, func(t *testing.T) {
				production(t)
				t.Setenv(name, value)

				msg := mustFail(t, name)

				if strings.Contains(msg, value) {
					t.Errorf("error %q reveals the key", msg)
				}
			})
		}
	}
}

func TestEveryProblemIsReportedAtOnce(t *testing.T) {
	production(t)
	t.Setenv("LOG_FORMAT", "xml")
	t.Setenv("AUTH_SESSION_TTL", "0s")
	t.Setenv("AUTH_SESSION_ENCRYPT_KEY", "short")

	mustFail(t, "LOG_FORMAT", "AUTH_SESSION_TTL", "AUTH_SESSION_ENCRYPT_KEY")
}

func TestInvalidSettingsAreRejected(t *testing.T) {
	cases := map[string]struct {
		vars map[string]string
		want string
	}{
		"unknown log format":       {map[string]string{"LOG_FORMAT": "xml"}, "LOG_FORMAT"},
		"unknown log level":        {map[string]string{"LOG_LEVEL": "verbose"}, "LOG_LEVEL"},
		"min above max conns":      {map[string]string{"DATABASE_MIN_CONNS": "20", "DATABASE_MAX_CONNS": "10"}, "DATABASE_MIN_CONNS"},
		"no body size limit":       {map[string]string{"HTTP_MAX_BODY_BYTES": "0"}, "HTTP_MAX_BODY_BYTES"},
		"no session lifetime":      {map[string]string{"AUTH_SESSION_TTL": "0s"}, "AUTH_SESSION_TTL"},
		"negative session life":    {map[string]string{"AUTH_SESSION_TTL": "-1h"}, "AUTH_SESSION_TTL"},
		"duration without unit":    {map[string]string{"HTTP_READ_TIMEOUT": "10"}, "HTTP_READ_TIMEOUT"},
		"not a boolean":            {map[string]string{"AUTH_SECURE_COOKIES": "yes please"}, "AUTH_SECURE_COOKIES"},
		"not a number of conns":    {map[string]string{"DATABASE_MAX_CONNS": "ten"}, "DATABASE_MAX_CONNS"},
		"not a number of bytes":    {map[string]string{"HTTP_MAX_BODY_BYTES": "1MB"}, "HTTP_MAX_BODY_BYTES"},
		"not a valid timeout unit": {map[string]string{"HTTP_IDLE_TIMEOUT": "1 minute"}, "HTTP_IDLE_TIMEOUT"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			production(t)
			for k, v := range tc.vars {
				t.Setenv(k, v)
			}
			mustFail(t, tc.want)
		})
	}
}

// --- Production rules ---------------------------------------------------

func TestInsecureCookiesAreOnlyAllowedInDevelopment(t *testing.T) {
	for _, env := range []string{"production", "staging", "dev-alice"} {
		t.Run(env, func(t *testing.T) {
			production(t)
			t.Setenv("APP_ENV", env)
			t.Setenv("AUTH_SECURE_COOKIES", "false")

			mustFail(t, "AUTH_SECURE_COOKIES")
		})
	}
	t.Run("development", func(t *testing.T) {
		production(t)
		t.Setenv("APP_ENV", "development")
		t.Setenv("AUTH_SECURE_COOKIES", "false")

		if cfg := mustLoad(t); cfg.Auth.SecureCookies {
			t.Error("SecureCookies = true, want false as configured")
		}
	})
}

var publicURLs = []string{"AUTH_ISSUER", "AUTH_REDIRECT_URL", "AUTH_POST_LOGIN_URL", "AUTH_POST_LOGOUT_URL"}

func TestPublicURLsMustUseHTTPSOutsideDevelopment(t *testing.T) {
	for _, name := range publicURLs {
		t.Run(name, func(t *testing.T) {
			production(t)
			t.Setenv(name, "http://example.com/path")

			mustFail(t, name)
		})
	}
}

func TestPlainHTTPURLsAreAllowedInDevelopment(t *testing.T) {
	production(t)
	t.Setenv("APP_ENV", "development")
	t.Setenv("AUTH_SECURE_COOKIES", "false")
	t.Setenv("AUTH_ISSUER", "http://localhost:8081")
	t.Setenv("AUTH_REDIRECT_URL", "http://localhost:8080/auth/callback")
	t.Setenv("AUTH_POST_LOGIN_URL", "http://localhost:5173/")
	t.Setenv("AUTH_POST_LOGOUT_URL", "http://localhost:5173/goodbye")

	mustLoad(t)
}

func TestPublicURLsMustBeAbsoluteInEveryEnvironment(t *testing.T) {
	for _, env := range []string{"development", "production"} {
		for _, name := range publicURLs {
			for _, value := range []string{"/auth/callback", "auth.example.com", "ftp://auth.example.com", "https://"} {
				t.Run(env+" "+name+" "+value, func(t *testing.T) {
					production(t)
					t.Setenv("APP_ENV", env)
					t.Setenv("AUTH_SECURE_COOKIES", "false")
					t.Setenv(name, value)

					mustFail(t, name)
				})
			}
		}
	}
}

func TestEachKeyMustBeDistinct(t *testing.T) {
	pairs := [][2]string{
		{"AUTH_COOKIE_HASH_KEY", "AUTH_COOKIE_ENCRYPT_KEY"},
		{"AUTH_COOKIE_HASH_KEY", "AUTH_SESSION_ENCRYPT_KEY"},
		{"AUTH_COOKIE_ENCRYPT_KEY", "AUTH_SESSION_ENCRYPT_KEY"},
	}
	for _, pair := range pairs {
		t.Run(pair[0]+" = "+pair[1], func(t *testing.T) {
			production(t)
			shared := newKey(t)
			t.Setenv(pair[0], shared)
			t.Setenv(pair[1], shared)

			msg := mustFail(t, pair[0], pair[1])

			if strings.Contains(msg, shared) {
				t.Errorf("error %q reveals the key", msg)
			}
		})
	}
}

func TestCORSOriginsMustBeExactOrigins(t *testing.T) {
	for _, origin := range []string{
		"*",                                // any origin: development only
		"https://app.example.com/",         // a path is not part of an origin
		"https://app.example.com/login",    // idem
		"app.example.com",                  // no scheme
		"https://user@app.example.com",     // credentials
		"https://app.example.com?debug=1",  // query
		"http://app.example.com",           // plain HTTP outside development
		"https://*.example.com",            // wildcards are not supported
		"https://app.example.com:notaport", // invalid port
	} {
		t.Run(origin, func(t *testing.T) {
			production(t)
			t.Setenv("HTTP_CORS_ALLOWED_ORIGINS", origin)

			mustFail(t, "HTTP_CORS_ALLOWED_ORIGINS")
		})
	}
}

func TestValidCORSOriginsAreAccepted(t *testing.T) {
	production(t)
	t.Setenv("HTTP_CORS_ALLOWED_ORIGINS", "https://app.example.com,https://admin.example.com:8443")

	cfg := mustLoad(t)

	want := []string{"https://app.example.com", "https://admin.example.com:8443"}
	if !slices.Equal(cfg.HTTP.CORSAllowedOrigins, want) {
		t.Errorf("CORS origins = %v, want %v", cfg.HTTP.CORSAllowedOrigins, want)
	}
}

func TestAnyOriginIsAllowedInDevelopmentOnly(t *testing.T) {
	production(t)
	t.Setenv("APP_ENV", "development")
	t.Setenv("HTTP_CORS_ALLOWED_ORIGINS", "*")

	mustLoad(t)
}

func TestLocalFrontendOriginIsAllowedInDevelopment(t *testing.T) {
	production(t)
	t.Setenv("APP_ENV", "development")
	t.Setenv("HTTP_CORS_ALLOWED_ORIGINS", "http://localhost:5173")

	mustLoad(t)
}

// --- Audit and client IP ---------------------------------------------------

func TestAuditIsOffByDefault(t *testing.T) {
	production(t)

	if mustLoad(t).Audit.Enabled {
		t.Error("audit is enabled by default, want it opt-in")
	}
}

func TestAuditCanBeEnabled(t *testing.T) {
	production(t)
	t.Setenv("AUDIT_ENABLED", "true")

	if !mustLoad(t).Audit.Enabled {
		t.Error("AUDIT_ENABLED=true did not enable the audit")
	}
}

func TestNoProxyIsTrustedByDefault(t *testing.T) {
	production(t)

	if proxies := mustLoad(t).HTTP.TrustedProxies(); len(proxies) != 0 {
		t.Errorf("trusted proxies = %v, want none", proxies)
	}
}

func TestTrustedProxiesAcceptNetworksAndAddresses(t *testing.T) {
	production(t)
	t.Setenv("HTTP_TRUSTED_PROXIES", "10.0.0.0/8, 192.0.2.10,2001:db8::/32")

	got := mustLoad(t).HTTP.TrustedProxies()

	want := []string{"10.0.0.0/8", "192.0.2.10/32", "2001:db8::/32"}
	if len(got) != len(want) {
		t.Fatalf("trusted proxies = %v, want %v", got, want)
	}
	for i := range want {
		if got[i].String() != want[i] {
			t.Errorf("trusted proxy %d = %s, want %s", i, got[i], want[i])
		}
	}
}

func TestInvalidTrustedProxiesAreRejected(t *testing.T) {
	for _, value := range []string{"10.0.0.0/33", "not-an-ip", "10.0.0.1:8080", "*"} {
		t.Run(value, func(t *testing.T) {
			production(t)
			t.Setenv("HTTP_TRUSTED_PROXIES", value)

			mustFail(t, "HTTP_TRUSTED_PROXIES")
		})
	}
}

// --- Messaging ---------------------------------------------------------------

func TestMessagingIsOffWithoutABroker(t *testing.T) {
	production(t)
	unset(t, "MESSAGING_URL")

	if cfg := mustLoad(t); cfg.Messaging.Enabled() {
		t.Error("messaging is enabled without MESSAGING_URL")
	}
}

func TestMessagingDefaultsToTheEventsExchange(t *testing.T) {
	production(t)

	cfg := mustLoad(t)

	if !cfg.Messaging.Enabled() || cfg.Messaging.Exchange != "events" {
		t.Errorf("messaging = enabled %v, exchange %q; want enabled on events", cfg.Messaging.Enabled(), cfg.Messaging.Exchange)
	}
}

func TestAuditNeedsABroker(t *testing.T) {
	production(t)
	unset(t, "MESSAGING_URL")
	t.Setenv("AUDIT_ENABLED", "true")

	mustFail(t, "AUDIT_ENABLED", "MESSAGING_URL")
}

func TestBrokerConnectionMustBeEncryptedOutsideDevelopment(t *testing.T) {
	production(t)
	t.Setenv("MESSAGING_URL", "amqp://api:broker-password@broker.internal:5672/api")

	msg := mustFail(t, "MESSAGING_URL")

	if strings.Contains(msg, "broker-password") {
		t.Errorf("error %q reveals the broker password", msg)
	}
}

func TestPlainBrokerConnectionIsAllowedInDevelopment(t *testing.T) {
	production(t)
	t.Setenv("APP_ENV", "development")
	t.Setenv("MESSAGING_URL", "amqp://guest:guest@localhost:5672/")

	mustLoad(t)
}

func TestInvalidBrokerURLIsRejectedWithoutRevealingIt(t *testing.T) {
	for _, value := range []string{"broker.internal:5671", "https://api:broker-password@broker.internal", "amqps://api:broker-password@/vhost"} {
		t.Run(value, func(t *testing.T) {
			production(t)
			t.Setenv("MESSAGING_URL", value)

			if msg := mustFail(t, "MESSAGING_URL"); strings.Contains(msg, "broker-password") {
				t.Errorf("error %q reveals the broker password", msg)
			}
		})
	}
}

func TestServiceNameIdentifiesTheService(t *testing.T) {
	for name, tc := range map[string]struct {
		value, want string
	}{
		"empty":         {value: "", want: "api"},
		"set":           {value: "billing-2", want: "billing-2"},
		"several words": {value: "billing.eu"},
		"wildcard":      {value: "#"},
		"uppercase":     {value: "Billing"},
	} {
		t.Run(name, func(t *testing.T) {
			production(t)
			t.Setenv("SERVICE_NAME", tc.value)

			cfg, err := config.Load()

			if tc.want == "" {
				if err == nil || !strings.Contains(err.Error(), "SERVICE_NAME") {
					t.Errorf("Load = %v, want an error about SERVICE_NAME", err)
				}
				return
			}
			if err != nil || cfg.ServiceName != tc.want {
				t.Errorf("service name = %q (err %v), want %q", cfg.ServiceName, err, tc.want)
			}
		})
	}
}
